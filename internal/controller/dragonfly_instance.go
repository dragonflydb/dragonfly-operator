/*
Copyright 2023 DragonflyDB authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	dfv1alpha1 "github.com/dragonflydb/dragonfly-operator/api/v1alpha1"
	"github.com/dragonflydb/dragonfly-operator/internal/resources"
	"github.com/go-logr/logr"
	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/maintnotifications"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	// dragonflyReadTimeout is the read timeout of the operator's Dragonfly clients.
	dragonflyReadTimeout = 10 * time.Second
	// replTakeoverTimeout bounds how long REPLTAKEOVER keeps the old master
	// locked down. It must stay below dragonflyReadTimeout so the operator receives
	// the reply instead of giving up while the old master is still locked.
	replTakeoverTimeout = 5 * time.Second
	// terminatingMasterProbeTimeout bounds the role probe of a terminating master, so a
	// master on a lost node delays the promotion fallback by at most this long.
	terminatingMasterProbeTimeout = 2 * time.Second
	// fenceConfirmWindow bounds how long the fence waits for a shut down master to stop
	// answering, and fenceRetryInterval how soon an unconfirmed fence is retried.
	fenceConfirmWindow = 1 * time.Second
	fenceRetryInterval = 500 * time.Millisecond
	// candidateRetryInterval is how soon a failover that lost its candidate chooses again.
	candidateRetryInterval = 200 * time.Millisecond
	// promotionClockSlack absorbs clock skew between nodes and the whole seconds of
	// uptime_in_seconds when a promotion mark is compared with a process start. A pod is
	// adopted only if its process started at least this long before the mark, so a
	// restart close to the mark is never adopted; such a pod is elected over instead.
	promotionClockSlack = 2 * time.Second
)

// DragonflyInstance is an abstraction over the `Dragonfly` CRD and provides methods to handle replication.
type DragonflyInstance struct {
	// Dragonfly is the relevant Dragonfly CRD that it performs actions over
	df *dfv1alpha1.Dragonfly

	client                client.Client
	log                   logr.Logger
	scheme                *runtime.Scheme
	eventRecorder         record.EventRecorder
	defaultDragonflyImage string
	redisClients          map[string]*redis.Client
}

// topologyLocks holds one mutex per Dragonfly instance, keyed by namespaced name.
var topologyLocks sync.Map

// lockTopology serializes the operator's topology changes for one Dragonfly
// instance: the pod lifecycle controller (failover and replica configuration) and the
// rolling update in the Dragonfly controller run in the same process and would
// otherwise pick, reconfigure or delete the same pods concurrently. It returns the
// unlock function.
func lockTopology(df *dfv1alpha1.Dragonfly) func() {
	return lockTopologyKey(client.ObjectKeyFromObject(df))
}

// lockTopologyKey is lockTopology for the Dragonfly instance named key.
func lockTopologyKey(key client.ObjectKey) func() {
	mu, _ := topologyLocks.LoadOrStore(key, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

// getRedisClient returns a cached Redis client for the given pod IP, creating
// one if it doesn't exist yet. All clients share the same configuration.
func (dfi *DragonflyInstance) getRedisClient(podIP string) *redis.Client {
	if dfi.redisClients == nil {
		dfi.redisClients = make(map[string]*redis.Client)
	}
	if c, ok := dfi.redisClients[podIP]; ok {
		return c
	}
	c := redis.NewClient(&redis.Options{
		ClientName:   resources.DragonflyOperatorName,
		Addr:         net.JoinHostPort(podIP, strconv.Itoa(resources.DragonflyAdminPort)),
		DialTimeout:  10 * time.Second,
		ReadTimeout:  dragonflyReadTimeout,
		WriteTimeout: 10 * time.Second,
		// Without this, go-redis ignores context deadlines and a probe bounded by a
		// short context waits out the full read timeout on an unresponsive pod.
		ContextTimeoutEnabled: true,
		// The reconciler requeues on failure; client retries only stall the worker.
		MaxRetries:    -1,
		DialerRetries: 1,
		MaintNotificationsConfig: &maintnotifications.Config{
			Mode: maintnotifications.ModeDisabled,
		},
	})
	dfi.redisClients[podIP] = c
	return c
}

// Close closes all cached Redis clients.
func (dfi *DragonflyInstance) Close() {
	for _, c := range dfi.redisClients {
		c.Close()
	}
	dfi.redisClients = nil
}

// configureReplication configures the given pod as a master and other pods as replicas
func (dfi *DragonflyInstance) configureReplication(ctx context.Context, master *corev1.Pod) error {
	dfi.log.Info("configuring replication")

	pods, err := dfi.getPods(ctx)
	if err != nil {
		dfi.log.Error(err, "failed to get dragonfly pods")
		return err
	}

	dfiStatus := dfi.getStatus()
	dfiStatus.Phase = PhaseConfiguring
	if err = dfi.patchStatus(ctx, dfiStatus); err != nil {
		dfi.log.Error(err, "failed to update the dragonfly status")
		return err
	}

	dfi.log.Info("configuring pod as master", "pod", master.Name, "ip", master.Status.PodIP)
	if err = dfi.replicaOfNoOne(ctx, master); err != nil {
		dfi.log.Error(err, "failed to configure master", "pod", master.Name)
		return err
	}

	dfiStatus.Phase = PhaseReady
	if err = dfi.patchStatus(ctx, dfiStatus); err != nil {
		dfi.log.Error(err, "failed to update the dragonfly status")
		return err
	}

	dfi.eventRecorder.Event(dfi.df, corev1.EventTypeNormal, "Replication", "Updated master instance")

	if dfi.df.Spec.EnableReplicationReadinessGate {
		if err = dfi.patchReplicationReadyCondition(ctx, master, true); err != nil {
			dfi.log.Error(err, "failed to patch replication ready condition on master", "pod", master.Name)
			return err
		}
	}

	for _, pod := range pods.Items {
		if pod.Name == master.Name {
			continue
		}

		ready, readyErr := dfi.isPodReady(ctx, &pod)
		if readyErr != nil {
			dfi.log.Error(readyErr, "failed to check pod readiness", "pod", pod.Name)
			return readyErr
		}

		if ready {
			if err = dfi.configureReplica(ctx, &pod, master.Status.PodIP); err != nil {
				dfi.log.Error(err, "failed to configure replica", "pod", pod.Name)
				return err
			}

			if dfi.df.Spec.EnableReplicationReadinessGate {
				stable, stableErr := dfi.isReplicaStable(ctx, &pod)
				if stableErr != nil {
					stable = false
				}
				if patchErr := dfi.patchReplicationReadyCondition(ctx, &pod, stable); patchErr != nil {
					dfi.log.Error(patchErr, "failed to patch replication ready condition on replica", "pod", pod.Name)
					return patchErr
				}
			}
		}
	}

	return nil
}

// configureReplica configures the given pod as a replica to the given master
func (dfi *DragonflyInstance) configureReplica(ctx context.Context, pod *corev1.Pod, masterIp string) error {
	dfi.log.Info("configuring pod as replica", "pod", pod.Name, "ip", pod.Status.PodIP)

	if err := dfi.replicaOf(ctx, pod, masterIp); err != nil {
		return err
	}

	return nil
}

// checkReplicaRole returns true if the given pod is a replica and is connected to the correct master.
func (dfi *DragonflyInstance) checkReplicaRole(ctx context.Context, pod *corev1.Pod, masterIp string) (bool, error) {
	redisClient := dfi.getRedisClient(pod.Status.PodIP)

	resp, err := redisClient.Info(ctx, "replication").Result()
	if err != nil {
		return false, err
	}

	var redisRole string
	for _, line := range strings.Split(resp, "\n") {
		if strings.Contains(line, "role") {
			redisRole = strings.Trim(strings.Split(line, ":")[1], "\r")
		}
	}

	if redisRole == resources.Master {
		return false, nil
	}

	var redisMasterIp string
	// check if it is connected to the right master
	for _, line := range strings.Split(resp, "\n") {
		if strings.Contains(line, "master_host") {
			redisMasterIp = strings.Trim(strings.Split(line, ":")[1], "\r")
		}
	}

	// for compatibility, label can be removed in future version
	// check if the masterIp matches either the label (for compatibility) or the annotation
	if masterIp != redisMasterIp {
		if masterIp != pod.Labels[resources.MasterIpLabelKey] && masterIp != pod.Annotations[resources.MasterIpAnnotationKey] {
			return false, nil
		}
	}

	return true, nil
}

// isReplicaStable returns true if the given replica is stable.
func (dfi *DragonflyInstance) isReplicaStable(ctx context.Context, pod *corev1.Pod) (bool, error) {
	redisClient := dfi.getRedisClient(pod.Status.PodIP)

	_, err := redisClient.Ping(ctx).Result()
	if err != nil {
		return false, err
	}

	info, err := redisClient.Info(ctx, "replication").Result()
	if err != nil {
		return false, err
	}

	if info == "" {
		return false, fmt.Errorf("empty info")
	}

	replicationData := parseInfoToMap(info)

	if val, ok := replicationData["master_sync_in_progress"]; ok && val == "1" {
		return false, nil
	}

	if val, ok := replicationData["master_link_status"]; ok && val != "up" {
		return false, nil
	}

	if val, ok := replicationData["master_last_io_seconds_ago"]; ok && val == "-1" {
		return false, nil
	}

	persistenceInfo, err := redisClient.Info(ctx, "persistence").Result()
	if err != nil {
		return false, err
	}

	persistenceData := parseInfoToMap(persistenceInfo)

	if val, ok := persistenceData["loading"]; ok && val != "0" && val != "" {
		return false, nil
	}

	if val, ok := persistenceData["load_state"]; ok && val != "" && val != "done" {
		return false, nil
	}

	return true, nil
}

// checkAndConfigureReplicas checks whether all replicas are configured correctly and if not configures them to the right master
func (dfi *DragonflyInstance) checkAndConfigureReplicas(ctx context.Context, masterIp string) error {
	pods, err := dfi.getPods(ctx)
	if err != nil {
		dfi.log.Error(err, "failed to get dragonfly pods")
		return err
	}

	for _, pod := range pods.Items {
		if isReplica(&pod) {
			dfi.log.Info("checking if replica is configured correctly", "pod", pod.Name)
			ok, err := dfi.checkReplicaRole(ctx, &pod, masterIp)
			if err != nil {
				return err
			}
			// Configure to the right master if not correct
			if !ok {
				dfi.log.Info("configuring pod as replica to the right master", "pod", pod.Name)
				if err := dfi.configureReplica(ctx, &pod, masterIp); err != nil {
					return err
				}
			}
		}

		if !roleExists(&pod) {
			ready, readyErr := dfi.isPodReady(ctx, &pod)
			if readyErr != nil {
				dfi.log.Error(readyErr, "failed to check pod readiness", "pod", pod.Name)
				return readyErr
			}

			if ready {
				if err := dfi.configureReplica(ctx, &pod, masterIp); err != nil {
					return err
				}
			}
		}
	}

	dfi.log.Info("All pods are configured correctly", "dfi", dfi.df.Name)
	return nil
}

// getStatefulSet gets the statefulset object for the dragonfly instance
func (dfi *DragonflyInstance) getStatefulSet(ctx context.Context) (*appsv1.StatefulSet, error) {
	dfi.log.Info("getting statefulset")
	var sts appsv1.StatefulSet
	if err := dfi.client.Get(ctx, client.ObjectKey{Namespace: dfi.df.Namespace, Name: dfi.df.Name}, &sts); err != nil {
		return nil, err
	}
	return &sts, nil
}

// getPods gets all the pods relevant to the dragonfly instance
func (dfi *DragonflyInstance) getPods(ctx context.Context) (*corev1.PodList, error) {
	dfi.log.Info("getting all pods relevant to the dragonfly instance")
	var pods corev1.PodList
	if err := dfi.client.List(ctx, &pods, client.InNamespace(dfi.df.Namespace), client.MatchingLabels{
		resources.DragonflyNameLabelKey:     dfi.df.Name,
		resources.KubernetesPartOfLabelKey:  resources.KubernetesPartOf,
		resources.KubernetesAppNameLabelKey: resources.KubernetesAppName,
	}); err != nil {
		return nil, err
	}

	return &pods, nil
}

// deletePod deletes the given pod only if it is still the instance that was observed.
// Pods are recreated under the same name, so a UID precondition prevents a stale
// read from deleting a pod that has already been replaced. A pod that is already
// gone or replaced is not an error: the caller is expected to requeue and re-evaluate.
func (dfi *DragonflyInstance) deletePod(ctx context.Context, pod *corev1.Pod) error {
	err := dfi.client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) {
		dfi.log.Info("pod was already deleted or replaced, skipping deletion", "pod", pod.Name, "uid", pod.UID)
		return nil
	}

	return err
}

// getMaster gets the master pod for the dragonfly instance
func (dfi *DragonflyInstance) getMaster(ctx context.Context) (*corev1.Pod, error) {
	var masterPods corev1.PodList

	matchingLabels := client.MatchingLabels{
		resources.DragonflyNameLabelKey:     dfi.df.Name,
		resources.KubernetesPartOfLabelKey:  resources.KubernetesPartOf,
		resources.KubernetesAppNameLabelKey: resources.KubernetesAppName,
		resources.RoleLabelKey:              resources.Master,
	}

	if dfi.getStatus().Phase == PhaseRollingUpdate || dfi.getStatus().IsRollingUpdate {
		statefulSet, err := dfi.getStatefulSet(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get statefulset: %w", err)
		}

		matchingLabels[appsv1.StatefulSetRevisionLabel] = statefulSet.Status.UpdateRevision

		if err = dfi.client.List(ctx, &masterPods, client.InNamespace(dfi.df.Namespace), matchingLabels); err != nil {
			return nil, fmt.Errorf("failed to list pods: %w", err)
		}
	}

	if dfi.getStatus().Phase == PhaseReady || dfi.getStatus().Phase == PhaseReadyOld || len(masterPods.Items) == 0 {
		delete(matchingLabels, appsv1.StatefulSetRevisionLabel)
		if err := dfi.client.List(ctx, &masterPods, client.InNamespace(dfi.df.Namespace), matchingLabels); err != nil {
			return nil, fmt.Errorf("failed to list pods: %w", err)
		}
	}

	if len(masterPods.Items) == 0 {
		return nil, ErrNoMaster
	}

	var healthyMasters []corev1.Pod
	for _, pod := range masterPods.Items {
		ready, readyErr := dfi.isPodReady(ctx, &pod)
		if readyErr != nil {
			return nil, fmt.Errorf("failed to verify master readiness: %w", readyErr)
		}
		if ready {
			healthyMasters = append(healthyMasters, pod)
		}
	}

	if len(healthyMasters) == 0 {
		return nil, ErrNoHealthyMaster
	}

	if len(healthyMasters) > 1 {
		return nil, ErrIncorrectMasters
	}

	return &healthyMasters[0], nil
}

// getReplicas gets all the replicas for the dragonfly instance
func (dfi *DragonflyInstance) getReplicas(ctx context.Context) (*corev1.PodList, error) {
	var replicas corev1.PodList
	if err := dfi.client.List(ctx, &replicas, client.InNamespace(dfi.df.Namespace), client.MatchingLabels{
		resources.DragonflyNameLabelKey:     dfi.df.Name,
		resources.KubernetesPartOfLabelKey:  resources.KubernetesPartOf,
		resources.KubernetesAppNameLabelKey: resources.KubernetesAppName,
		resources.RoleLabelKey:              resources.Replica,
	}); err != nil {
		return nil, err
	}

	return &replicas, nil
}

// getHealthyPod gets the first healthy pod for the dragonfly instance
func (dfi *DragonflyInstance) getHealthyPod(ctx context.Context) (*corev1.Pod, error) {
	pods, err := dfi.getPods(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dragonfly pods: %w", err)
	}

	for _, pod := range pods.Items {
		ready, readyErr := dfi.isPodReady(ctx, &pod)
		if readyErr != nil {
			return nil, fmt.Errorf("failed to verify pod readiness: %w", readyErr)
		}
		if ready {
			return &pod, nil
		}
	}

	return nil, fmt.Errorf("no healthy pod found")
}

// getStatus gets the status of the dragonfly instance
func (dfi *DragonflyInstance) getStatus() dfv1alpha1.DragonflyStatus {
	return dfi.df.Status
}

// patchStatus patches the status of the dragonfly instance
func (dfi *DragonflyInstance) patchStatus(ctx context.Context, status dfv1alpha1.DragonflyStatus) error {
	dfi.log.Info("updating status", "status", status)

	patchFrom := client.MergeFrom(dfi.df.DeepCopy())
	dfi.df.Status = status
	if err := dfi.client.Status().Patch(ctx, dfi.df, patchFrom); err != nil {
		return err
	}

	return nil
}

// isTerminating returns true if the dragonfly instance is being deleted
func (dfi *DragonflyInstance) isTerminating() bool {
	return dfi.df.ObjectMeta.DeletionTimestamp != nil
}

// detectOldMasters checks whether there are any old masters and deletes them
func (dfi *DragonflyInstance) detectOldMasters(ctx context.Context, updateRevision string) error {
	var masterPods corev1.PodList

	if err := dfi.client.List(ctx, &masterPods, client.InNamespace(dfi.df.Namespace), client.MatchingLabels{
		resources.DragonflyNameLabelKey:     dfi.df.Name,
		resources.KubernetesPartOfLabelKey:  resources.KubernetesPartOf,
		resources.KubernetesAppNameLabelKey: resources.KubernetesAppName,
		resources.RoleLabelKey:              resources.Master,
	}); err != nil {
		return fmt.Errorf("failed to list pods: %w", err)
	}

	for _, pod := range masterPods.Items {
		if !isPodOnLatestVersion(&pod, updateRevision) {
			dfi.log.Info("deleting old master pod", "pod", pod.Name, "pod_revision", pod.Labels[appsv1.StatefulSetRevisionLabel], "update_revision", updateRevision)
			if err := dfi.deletePod(ctx, &pod); err != nil {
				return fmt.Errorf("failed to delete pod: %w", err)
			}
		}
	}

	return nil
}

// replicaOf configures the pod as a replica to the given master instance
func (dfi *DragonflyInstance) replicaOf(ctx context.Context, pod *corev1.Pod, masterIp string) error {
	redisClient := dfi.getRedisClient(pod.Status.PodIP)

	// Determine if we're switching from master to replica, or just pointing to a new master
	wasMaster, err := dfi.hasMasterRole(ctx, redisClient)
	if err != nil {
		return fmt.Errorf("failed to determine the current role of the instance: %w", err)
	}

	// Sanitize masterIp in case ipv6
	masterIp = sanitizeIp(masterIp)

	if dfi.df.Spec.Snapshot != nil && dfi.df.Spec.Snapshot.EnableOnMasterOnly {
		dfi.log.Info("clearing snapshot cron schedule on replica", "pod", pod.Name)
		if _, err := redisClient.ConfigSet(ctx, "snapshot_cron", "").Result(); err != nil {
			return fmt.Errorf("failed to clear snapshot_cron on replica %s: %w", pod.Name, err)
		}
	}

	dfi.log.Info("Trying to invoke SLAVE OF command", "pod", pod.Name, "master", masterIp, "addr", redisClient.Options().Addr)
	resp, err := redisClient.SlaveOf(ctx, masterIp, strconv.Itoa(resources.DragonflyAdminPort)).Result()
	if err != nil {
		return fmt.Errorf("error running SLAVE OF command: %s", err)
	}

	if resp != "OK" {
		return fmt.Errorf("response of `SLAVE OF` on replica is not OK: %s", resp)
	}

	dfi.log.Info("Marking pod role as replica", "pod", pod.Name, "masterIp", masterIp)
	patch := client.MergeFrom(pod.DeepCopy())
	pod.Labels[resources.RoleLabelKey] = resources.Replica
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Annotations[resources.MasterIpAnnotationKey] = masterIp
	clearPromotionMark(pod)

	// for compatibility, to be removed in future version
	ip := net.ParseIP(masterIp)
	if ip != nil && ip.To4() != nil {
		pod.Labels[resources.MasterIpLabelKey] = masterIp
	}

	if err := dfi.client.Patch(ctx, pod, patch); err != nil {
		return fmt.Errorf("could not update replica metadata: %w", err)
	}

	if wasMaster {
		// Prevent clients from sending commands to this old master
		dfi.disconnectClients(ctx, redisClient, pod)
	}

	return nil
}

// replicaOfNoOne configures the pod as a master along while updating other pods to be replicas
func (dfi *DragonflyInstance) replicaOfNoOne(ctx context.Context, pod *corev1.Pod) error {
	redisClient := dfi.getRedisClient(pod.Status.PodIP)

	dfi.log.Info("running SLAVE OF NO ONE command", "pod", pod.Name, "addr", redisClient.Options().Addr)
	resp, err := redisClient.SlaveOf(ctx, "NO", "ONE").Result()
	if err != nil {
		return fmt.Errorf("error running SLAVE OF NO ONE command: %w", err)
	}

	if resp != "OK" {
		return fmt.Errorf("response of `SLAVE OF NO ONE` on master is not OK: %s", resp)
	}

	return dfi.labelAsMaster(ctx, pod)
}

// labelAsMaster records that pod serves as master: it sets the snapshot schedule if
// only the master snapshots, labels the pod master and clears the promotion mark.
func (dfi *DragonflyInstance) labelAsMaster(ctx context.Context, pod *corev1.Pod) error {
	if dfi.df.Spec.Snapshot != nil && dfi.df.Spec.Snapshot.EnableOnMasterOnly {
		dfi.log.Info("setting snapshot cron schedule on master", "pod", pod.Name)
		cron := dfi.df.Spec.Snapshot.Cron
		if _, err := dfi.getRedisClient(pod.Status.PodIP).ConfigSet(ctx, "snapshot_cron", cron).Result(); err != nil {
			return fmt.Errorf("failed to set snapshot_cron on master %s: %w", pod.Name, err)
		}
	}

	masterIp := pod.Status.PodIP

	dfi.log.Info("Marking pod role as master", "pod", pod.Name, "masterIp", masterIp)
	patch := client.MergeFrom(pod.DeepCopy())
	pod.Labels[resources.RoleLabelKey] = resources.Master
	delete(pod.Labels, resources.MasterIpLabelKey)

	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Annotations[resources.MasterIpAnnotationKey] = masterIp
	clearPromotionMark(pod)

	if err := dfi.client.Patch(ctx, pod, patch); err != nil {
		return fmt.Errorf("failed to update the role label on the pod: %w", err)
	}

	return nil
}

// markPromoting records on pod that the operator is about to promote it, before it
// runs REPLTAKEOVER or SLAVE OF NO ONE (see resources.PromotingFromAnnotationKey). The
// mark names the pod's current container and the time it was written, so a restart of
// the pod after this point voids it (see findPromotedReplica).
func (dfi *DragonflyInstance) markPromoting(ctx context.Context, pod *corev1.Pod, from string) error {
	patch := client.MergeFrom(pod.DeepCopy())
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Annotations[resources.PromotingFromAnnotationKey] = from
	pod.Annotations[resources.PromotingContainerAnnotationKey] = dragonflyContainerID(pod)
	pod.Annotations[resources.PromotingSinceAnnotationKey] = time.Now().UTC().Format(time.RFC3339Nano)
	if err := dfi.client.Patch(ctx, pod, patch); err != nil {
		return fmt.Errorf("failed to mark pod %s for promotion: %w", pod.Name, err)
	}
	return nil
}

// clearPromotionMark removes the promotion mark from pod's annotations.
func clearPromotionMark(pod *corev1.Pod) {
	delete(pod.Annotations, resources.PromotingFromAnnotationKey)
	delete(pod.Annotations, resources.PromotingContainerAnnotationKey)
	delete(pod.Annotations, resources.PromotingSinceAnnotationKey)
}

// findPromotedReplica returns the pod that the operator marked for promotion and
// that already serves as master, as after a REPLTAKEOVER or SLAVE OF NO ONE whose
// metadata update failed or was cut short by an operator restart. It returns nil
// unless exactly one such pod exists.
//
// A pod that restarted empty also answers as master, which is why only a marked pod
// still running the marked incarnation is adopted: the same dragonfly container, and
// a Dragonfly process that started before the mark (by its live uptime, which also
// catches a restart the cached pod status does not show yet).
//
// A marked pod of that incarnation that is ready but cannot be probed may already be
// master, and an election in its place could promote a stale replica, so the probe
// error is returned and the caller retries instead of electing. This blocks failover
// while such a pod is unreachable but still reported ready; once Kubernetes reports it
// not ready (a lost node: about 40 s), it is skipped and the election goes ahead.
func (dfi *DragonflyInstance) findPromotedReplica(ctx context.Context) (*corev1.Pod, error) {
	pods, err := dfi.getPods(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to list dragonfly pods: %w", err)
	}

	var promoted []*corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		if _, marked := pod.Annotations[resources.PromotingFromAnnotationKey]; !marked || isMaster(pod) {
			continue
		}
		since, err := time.Parse(time.RFC3339Nano, pod.Annotations[resources.PromotingSinceAnnotationKey])
		container := pod.Annotations[resources.PromotingContainerAnnotationKey]
		if err != nil || container == "" || container != dragonflyContainerID(pod) {
			dfi.log.Info("pod marked for promotion runs another container than the marked one, not adopting it", "pod", pod.Name)
			continue
		}
		ready, err := dfi.isPodReady(ctx, pod)
		if err != nil {
			return nil, fmt.Errorf("failed to check pod %s marked for promotion: %w", pod.Name, err)
		}
		if !ready {
			continue
		}
		role, started, err := dfi.roleAndStart(ctx, pod)
		if err != nil {
			return nil, fmt.Errorf("failed to probe pod %s marked for promotion: %w", pod.Name, err)
		}
		if role != resources.Master {
			continue
		}
		if !started.Before(since.Add(-promotionClockSlack)) {
			dfi.log.Info("pod marked for promotion restarted after the mark, not adopting it", "pod", pod.Name, "started", started, "marked", since)
			continue
		}
		promoted = append(promoted, pod)
	}
	if len(promoted) > 1 {
		dfi.log.Info("more than one pod marked for promotion serves as master, electing instead", "count", len(promoted))
		return nil, nil
	}
	if len(promoted) == 0 {
		return nil, nil
	}
	return promoted[0], nil
}

// roleAndStart probes pod's replication role and estimates when its Dragonfly process
// started, from INFO server's uptime_in_seconds, within terminatingMasterProbeTimeout.
func (dfi *DragonflyInstance) roleAndStart(ctx context.Context, pod *corev1.Pod) (string, time.Time, error) {
	probeCtx, cancel := context.WithTimeout(ctx, terminatingMasterProbeTimeout)
	defer cancel()
	role, err := dfi.getRedisRole(probeCtx, pod)
	if err != nil || role != resources.Master {
		return role, time.Time{}, err
	}
	info, err := dfi.getRedisClient(pod.Status.PodIP).Info(probeCtx, "server").Result()
	if err != nil {
		return "", time.Time{}, err
	}
	uptime, err := strconv.ParseInt(parseInfoToMap(info)["uptime_in_seconds"], 10, 64)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("no uptime in INFO server of pod %s: %w", pod.Name, err)
	}
	return role, time.Now().Add(-time.Duration(uptime) * time.Second), nil
}

// completeHandover finishes a handover to newMaster, which already serves as master:
// it labels newMaster, deletes oldMaster if given, marks the instance ready and points
// every other ready pod at newMaster.
func (dfi *DragonflyInstance) completeHandover(ctx context.Context, newMaster, oldMaster *corev1.Pod) error {
	if err := dfi.labelAsMaster(ctx, newMaster); err != nil {
		return err
	}

	if oldMaster != nil {
		// The old master is usually terminating already; this only makes sure it goes.
		dfi.log.Info("deleting old master", "pod", oldMaster.Name)
		if err := dfi.deletePod(ctx, oldMaster); err != nil {
			return fmt.Errorf("failed to delete pod: %w", err)
		}
	}

	status := dfi.getStatus()
	status.Phase = PhaseReady
	if err := dfi.patchStatus(ctx, status); err != nil {
		return fmt.Errorf("failed to update the dragonfly status: %w", err)
	}

	if dfi.df.Spec.EnableReplicationReadinessGate {
		if err := dfi.patchReplicationReadyCondition(ctx, newMaster, true); err != nil {
			return fmt.Errorf("failed to patch replication ready condition on master: %w", err)
		}
	}

	if err := dfi.deleteMasterRoleLabels(ctx, func(p *corev1.Pod) bool { return p.Name == newMaster.Name }); err != nil {
		return fmt.Errorf("failed to delete the old master role label: %w", err)
	}

	pods, err := dfi.getPods(ctx)
	if err != nil {
		return fmt.Errorf("failed to list dragonfly pods: %w", err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Name == newMaster.Name {
			continue
		}
		if ready, readyErr := dfi.isPodReady(ctx, pod); readyErr != nil || !ready {
			continue
		}
		if err = dfi.configureReplica(ctx, pod, newMaster.Status.PodIP); err != nil {
			return fmt.Errorf("failed to configure pod as replica: %w", err)
		}
	}

	return nil
}

// disconnectClients disconnects all non-replication clients from a pod.
func (dfi *DragonflyInstance) disconnectClients(ctx context.Context, redisClient *redis.Client, pod *corev1.Pod) {
	dfi.log.Info("disconnecting clients from replica", "pod", pod.Name)
	clientList, err := redisClient.ClientList(ctx).Result()
	if err != nil {
		dfi.log.Error(err, "failed to get client list from replica", "pod", pod.Name)
		return
	}

	clients := []string{}
	for _, clientInfo := range strings.Split(clientList, "\n") {
		if clientInfo == "" {
			continue
		}
		// Example clientInfo: "id=2 addr=10.42.1.123:50342 ... name=..."
		// Avoid killing replication clients, internal clients, or this connection
		if strings.Contains(clientInfo, "addr=127.0.0.1") ||
			strings.Contains(clientInfo, "addr=::1") ||
			strings.Contains(clientInfo, "addr=[::1]") ||
			strings.Contains(clientInfo, "name=repl_") ||
			strings.Contains(clientInfo, "name=dragonfly-operator") {
			continue
		}

		parts := strings.Split(clientInfo, " ")
		for _, part := range parts {
			if strings.HasPrefix(part, "addr=") {
				addr := strings.TrimPrefix(part, "addr=")
				if _, err := redisClient.ClientKill(ctx, addr).Result(); err != nil {
					// Log and continue, don't block for a single failed kill
					dfi.log.Error(err, "failed to kill client", "addr", addr)
				} else {
					clients = append(clients, addr)
				}
				break
			}
		}
	}
	dfi.log.Info("killed clients", "pod", pod.Name, "clients", clients)
}

// hasMasterRole returns true if the given pod is a master based on the replication info.
func (dfi *DragonflyInstance) hasMasterRole(ctx context.Context, redisClient *redis.Client) (bool, error) {
	replInfo, err := redisClient.Info(ctx, "replication").Result()
	if err != nil {
		return false, err
	}
	return strings.Contains(replInfo, "role:master"), nil
}

// podManagementPolicyOrDefault treats an empty policy as OrderedReady, which
// is the Kubernetes StatefulSet default. An unset spec field and a StatefulSet
// created before this field existed are therefore the same policy.
func podManagementPolicyOrDefault(policy appsv1.PodManagementPolicyType) appsv1.PodManagementPolicyType {
	if policy == "" {
		return appsv1.OrderedReadyPodManagement
	}
	return policy
}

// reconcileResources creates or updates the dragonfly resources
func (dfi *DragonflyInstance) reconcileResources(ctx context.Context) error {
	dfResources, err := resources.GenerateDragonflyResources(dfi.df, dfi.defaultDragonflyImage)
	if err != nil {
		return fmt.Errorf("failed to generate dragonfly resources: %w", err)
	}
	for _, desired := range dfResources {
		dfi.log.Info("reconciling dragonfly resource", "kind", getGVK(desired, dfi.scheme).Kind, "namespace", desired.GetNamespace(), "Name", desired.GetName())

		existing := desired.DeepCopyObject().(client.Object)
		err = dfi.client.Get(ctx, client.ObjectKey{
			Namespace: desired.GetNamespace(),
			Name:      desired.GetName(),
		}, existing)
		if err != nil {
			if !apierrors.IsNotFound(err) {
				return fmt.Errorf("failed to get resource: %w", err)
			}
			// Resource does not exist, create it
			if err := controllerutil.SetControllerReference(dfi.df, desired, dfi.scheme); err != nil {
				return fmt.Errorf("failed to set controller reference: %w", err)
			}
			err = dfi.client.Create(ctx, desired)
			if err != nil {
				return fmt.Errorf("failed to create resource: %w", err)
			}
			dfi.log.Info("created resource", "resource", desired.GetName())
			continue
		}
		// Resource exists, prepare desired for potential update
		if err := controllerutil.SetControllerReference(dfi.df, desired, dfi.scheme); err != nil {
			return fmt.Errorf("failed to set controller reference: %w", err)
		}
		// Special handling for StatefulSets to preserve immutable fields.
		// VolumeClaimTemplates, Selector, ServiceName, and PodManagementPolicy
		// cannot be changed after creation. Copy them from existing so they
		// never appear as a diff. Applying a new value requires deleting and
		// recreating the Dragonfly instance.
		if stsDesired, ok := desired.(*appsv1.StatefulSet); ok {
			if stsExisting, ok := existing.(*appsv1.StatefulSet); ok {
				if !volumeClaimTemplatesEqual(stsDesired.Spec.VolumeClaimTemplates, stsExisting.Spec.VolumeClaimTemplates) {
					dfi.log.Info("VolumeClaimTemplates change detected but cannot be applied to an existing StatefulSet; delete and recreate the Dragonfly instance to change PVC configuration",
						"resource", stsDesired.Name)
					dfi.eventRecorder.Event(dfi.df, corev1.EventTypeWarning, "ImmutableField",
						"VolumeClaimTemplates change ignored: delete and recreate the Dragonfly instance to apply PVC configuration changes")
				}
				if podManagementPolicyOrDefault(stsDesired.Spec.PodManagementPolicy) != podManagementPolicyOrDefault(stsExisting.Spec.PodManagementPolicy) {
					dfi.log.Info("PodManagementPolicy change detected but cannot be applied to an existing StatefulSet; delete and recreate the Dragonfly instance to change it",
						"resource", stsDesired.Name,
						"existing", podManagementPolicyOrDefault(stsExisting.Spec.PodManagementPolicy),
						"desired", podManagementPolicyOrDefault(stsDesired.Spec.PodManagementPolicy))
					dfi.eventRecorder.Event(dfi.df, corev1.EventTypeWarning, "ImmutableField",
						"PodManagementPolicy change ignored: delete and recreate the Dragonfly instance to apply it")
				}
				stsDesired.Spec.VolumeClaimTemplates = stsExisting.Spec.VolumeClaimTemplates
				stsDesired.Spec.Selector = stsExisting.Spec.Selector
				stsDesired.Spec.ServiceName = stsExisting.Spec.ServiceName
				stsDesired.Spec.PodManagementPolicy = stsExisting.Spec.PodManagementPolicy
			}
		}
		// Special handling for Services to preserve immutable fields
		if svcDesired, ok := desired.(*corev1.Service); ok {
			if svcExisting, ok := existing.(*corev1.Service); ok {
				svcDesired.Spec.ClusterIP = svcExisting.Spec.ClusterIP
				svcDesired.Spec.IPFamilies = svcExisting.Spec.IPFamilies
				svcDesired.Spec.IPFamilyPolicy = svcExisting.Spec.IPFamilyPolicy
				// Preserve NodePorts for NodePort and LoadBalancer services
				if svcDesired.Spec.Type == corev1.ServiceTypeNodePort || svcDesired.Spec.Type == corev1.ServiceTypeLoadBalancer {
					for i := range svcDesired.Spec.Ports {
						for j := range svcExisting.Spec.Ports {
							if svcDesired.Spec.Ports[i].Name == svcExisting.Spec.Ports[j].Name {
								svcDesired.Spec.Ports[i].NodePort = svcExisting.Spec.Ports[j].NodePort
								break
							}
						}
					}
				}
				// Also preserve HealthCheckNodePort if external
				if svcDesired.Spec.Type == corev1.ServiceTypeNodePort || svcDesired.Spec.Type == corev1.ServiceTypeLoadBalancer {
					svcDesired.Spec.ExternalTrafficPolicy = svcExisting.Spec.ExternalTrafficPolicy
					if svcDesired.Spec.Type == corev1.ServiceTypeLoadBalancer &&
						svcExisting.Spec.ExternalTrafficPolicy == corev1.ServiceExternalTrafficPolicyLocal {
						svcDesired.Spec.HealthCheckNodePort = svcExisting.Spec.HealthCheckNodePort
					}
				}
				// LoadBalancerClass is immutable once set and is commonly injected by
				// a webhook (e.g. AWS Load Balancer Controller sets service.k8s.aws/nlb).
				// It must stay unset when switching away from LoadBalancer, so only
				// preserve it while the type is still LoadBalancer.
				if svcDesired.Spec.Type == corev1.ServiceTypeLoadBalancer {
					svcDesired.Spec.LoadBalancerClass = svcExisting.Spec.LoadBalancerClass
				}
			}
		}
		// Compare specs; skip if no changes
		if resourceSpecsEqual(desired, existing) {
			dfi.log.Info("no changes detected, skipping update", "resource", desired.GetName())
			continue
		}
		// Update if specs differ
		patch := client.MergeFrom(existing.DeepCopyObject().(client.Object))
		// Use the desired object as the source of truth for annotations and
		// labels. The previous merge copied desired keys on top of the live
		// object's existing map, so annotations/labels removed from the spec
		// could never be deleted from the running resource. Setting directly
		// from desired keeps the live object in sync with the spec, matching
		// how copyDesiredPayload treats Spec/Data as authoritative.
		existing.SetAnnotations(desired.GetAnnotations())
		existing.SetLabels(desired.GetLabels())

		copyDesiredPayload(desired, existing)

		if err = dfi.client.Patch(ctx, existing, patch); err != nil {
			return fmt.Errorf("failed to patch resource: %w", err)
		}
		dfi.log.Info("patched resource", "resource", desired.GetName())
	}
	if dfi.df.Spec.Replicas < 2 || !dfi.df.Spec.Pdb.PdbEnabled() {
		if err = dfi.client.Delete(ctx, &policyv1.PodDisruptionBudget{
			ObjectMeta: metav1.ObjectMeta{
				Name:      dfi.df.Name,
				Namespace: dfi.df.Namespace,
			},
		}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete pod disruption budget: %w", err)
		}
	}
	status := dfi.getStatus()
	if status.Phase == "" {
		status.Phase = PhaseResourcesCreated
		if err = dfi.patchStatus(ctx, status); err != nil {
			return fmt.Errorf("failed to update the dragonfly object")
		}
		dfi.eventRecorder.Event(dfi.df, corev1.EventTypeNormal, "Resources", "Created resources")
	}
	return nil
}

// copyDesiredPayload copies the type-specific payload from desired into existing
// so that client.Patch sends the intended change. ConfigMap has no .Spec — its
// payload lives in .Data/.BinaryData — so the generic reflection path silently
// no-ops on it; handle that case explicitly.
func copyDesiredPayload(desired, existing client.Object) {
	if cmDesired, ok := desired.(*corev1.ConfigMap); ok {
		if cmExisting, ok := existing.(*corev1.ConfigMap); ok {
			cmExisting.Data = cmDesired.Data
			cmExisting.BinaryData = cmDesired.BinaryData
			return
		}
	}
	desiredV := reflect.ValueOf(desired).Elem()
	existingV := reflect.ValueOf(existing).Elem()
	desiredSpec := desiredV.FieldByName("Spec")
	existingSpec := existingV.FieldByName("Spec")
	if desiredSpec.IsValid() && existingSpec.IsValid() {
		existingSpec.Set(desiredSpec)
	}
}

// volumeClaimTemplatesEqual compares only the fields the operator sets on
// VolumeClaimTemplates, ignoring fields populated by the API server
// (TypeMeta, status, defaulted volumeMode).
func volumeClaimTemplatesEqual(desired, existing []corev1.PersistentVolumeClaim) bool {
	if len(desired) != len(existing) {
		return false
	}
	for i := range desired {
		d, e := &desired[i], &existing[i]
		if d.Name != e.Name {
			return false
		}
		if !equality.Semantic.DeepEqual(d.Labels, e.Labels) ||
			!equality.Semantic.DeepEqual(d.Annotations, e.Annotations) {
			return false
		}
		if !equality.Semantic.DeepEqual(defaultedPVCSpec(d.Spec), defaultedPVCSpec(e.Spec)) {
			return false
		}
	}
	return true
}

// defaultedPVCSpec applies the API server defaults to a PVC spec.
func defaultedPVCSpec(spec corev1.PersistentVolumeClaimSpec) corev1.PersistentVolumeClaimSpec {
	out := *spec.DeepCopy()
	if out.VolumeMode == nil {
		fs := corev1.PersistentVolumeFilesystem
		out.VolumeMode = &fs
	}
	return out
}

// Helper function to compare resource specs (add to the file)
func resourceSpecsEqual(desired, existing client.Object) bool {
	// Compare metadata labels and annotations
	if !reflect.DeepEqual(desired.GetLabels(), existing.GetLabels()) || !reflect.DeepEqual(desired.GetAnnotations(), existing.GetAnnotations()) {
		return false
	}
	// ConfigMaps store content in .Data, not .Spec — compare Data directly.
	if cmDesired, ok := desired.(*corev1.ConfigMap); ok {
		if cmExisting, ok := existing.(*corev1.ConfigMap); ok {
			return reflect.DeepEqual(cmDesired.Data, cmExisting.Data)
		}
	}
	// Compare only the .Spec field using reflection
	desiredV := reflect.ValueOf(desired).Elem()
	existingV := reflect.ValueOf(existing).Elem()
	desiredSpec := desiredV.FieldByName("Spec")
	existingSpec := existingV.FieldByName("Spec")
	if !desiredSpec.IsValid() || !existingSpec.IsValid() {
		return true // No spec field, consider equal
	}
	return reflect.DeepEqual(desiredSpec.Interface(), existingSpec.Interface())
}

func parseInfoToMap(info string) map[string]string {
	data := make(map[string]string)
	for _, line := range strings.Split(info, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.TrimSpace(parts[0])
		value := strings.TrimSpace(strings.TrimSuffix(parts[1], "\r"))
		data[key] = value
	}
	return data
}

func (dfi *DragonflyInstance) isDatasetLoaded(ctx context.Context, pod *corev1.Pod) (bool, error) {
	if pod.Status.PodIP == "" {
		return false, nil
	}

	redisClient := dfi.getRedisClient(pod.Status.PodIP)

	// Bound the call so an unreachable pod does not block the reconciler on dial retries
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	persistenceInfo, err := redisClient.Info(ctx, "persistence").Result()
	if err != nil {
		return false, err
	}

	data := parseInfoToMap(persistenceInfo)

	if val, ok := data["loading"]; ok && val != "" && val != "0" {
		return false, nil
	}

	if val, ok := data["load_state"]; ok && val != "" && val != "done" {
		return false, nil
	}

	return true, nil
}

func (dfi *DragonflyInstance) isPodReady(ctx context.Context, pod *corev1.Pod) (bool, error) {
	if !isRunningAndReady(pod) || isTerminating(pod) {
		return false, nil
	}

	loaded, err := dfi.isDatasetLoaded(ctx, pod)
	if err != nil {
		return false, fmt.Errorf("failed to determine dataset load status: %w", err)
	}

	return loaded, nil
}

// patchReplicationReadyCondition sets or updates the dragonflydb.io/replication-ready
// condition on the pod's status. This condition is used as a ReadinessGate so that
// Kubernetes (and the PDB) considers a pod not-ready while replication is in progress.
func (dfi *DragonflyInstance) patchReplicationReadyCondition(ctx context.Context, pod *corev1.Pod, ready bool) error {
	condType := corev1.PodConditionType(resources.ReplicationReadyConditionType)
	desiredStatus := corev1.ConditionFalse
	if ready {
		desiredStatus = corev1.ConditionTrue
	}

	for _, c := range pod.Status.Conditions {
		if c.Type == condType && c.Status == desiredStatus {
			return nil
		}
	}

	dfi.log.Info("patching replication ready condition", "pod", pod.Name, "ready", ready)

	patchFrom := client.MergeFrom(pod.DeepCopy())

	now := metav1.Now()
	found := false
	for i, c := range pod.Status.Conditions {
		if c.Type == condType {
			pod.Status.Conditions[i].Status = desiredStatus
			pod.Status.Conditions[i].LastTransitionTime = now
			found = true
			break
		}
	}
	if !found {
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type:               condType,
			Status:             desiredStatus,
			LastTransitionTime: now,
		})
	}

	if err := dfi.client.Status().Patch(ctx, pod, patchFrom); err != nil {
		return fmt.Errorf("failed to patch replication ready condition on pod %s: %w", pod.Name, err)
	}
	return nil
}

// detectRollingUpdate checks whether the pod spec has changed and performs a rolling update if needed
func (dfi *DragonflyInstance) detectRollingUpdate(ctx context.Context) (dfv1alpha1.DragonflyStatus, error) {
	dfi.log.Info("checking if pod spec has changed")
	status := dfi.getStatus()
	statefulSet, err := dfi.getStatefulSet(ctx)
	if err != nil {
		return status, fmt.Errorf("failed to get statefulset: %w", err)
	}

	pods, err := dfi.getPods(ctx)
	if err != nil {
		return status, fmt.Errorf("failed to get dragonfly pods: %w", err)
	}

	if needRollingUpdate(pods, statefulSet) {
		dfi.log.Info("pod spec has changed, performing a rollout")
		dfi.eventRecorder.Event(dfi.df, corev1.EventTypeNormal, "Rollout", "Starting a rollout")

		status.Phase = PhaseRollingUpdate
		if err = dfi.patchStatus(ctx, status); err != nil {
			return status, fmt.Errorf("failed to update the dragonfly status: %w", err)
		}
		dfi.eventRecorder.Event(dfi.df, corev1.EventTypeNormal, "Resources", "Performing a rollout")
	}
	return status, nil
}

// deleteMasterRoleLabels deletes the master role label from every pod for which
// keep is nil or false.
func (dfi *DragonflyInstance) deleteMasterRoleLabels(ctx context.Context, keep func(*corev1.Pod) bool) error {
	pods, err := dfi.getPods(ctx)
	if err != nil {
		return fmt.Errorf("failed to get dragonfly pods: %w", err)
	}

	for _, pod := range pods.Items {
		if isMaster(&pod) && (keep == nil || !keep(&pod)) {
			if err = dfi.deleteRoleLabel(ctx, &pod); err != nil {
				return err
			}
		}
	}

	return nil
}

// deleteRoleLabel deletes the role label from the given pod
func (dfi *DragonflyInstance) deleteRoleLabel(ctx context.Context, pod *corev1.Pod) error {
	dfi.log.Info("deleting pod role label", "pod", pod.Name, "role", pod.Labels[resources.RoleLabelKey])

	patchFrom := client.MergeFrom(pod.DeepCopy())
	delete(pod.Labels, resources.RoleLabelKey)

	if err := dfi.client.Patch(ctx, pod, patchFrom); err != nil {
		dfi.log.Error(err, "failed to update the role label", "pod", pod.Name)
		return err
	}

	if dfi.df.Spec.EnableReplicationReadinessGate {
		if err := dfi.patchReplicationReadyCondition(ctx, pod, false); err != nil {
			dfi.log.Error(err, "failed to clear replication ready condition after role removal", "pod", pod.Name)
			return err
		}
	}

	return nil
}

// allPodsHealthyAndHaveRole checks whether all pods are healthy, and deletes pods that are outdated and failed to start
func (dfi *DragonflyInstance) allPodsHealthyAndHaveRole(ctx context.Context, updateRevision string) (ctrl.Result, error) {
	pods, err := dfi.getPods(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get dragonfly pods: %w", err)
	}

	// Sort pods by name to ensure deterministic deletion order across concurrent reconciles.
	sort.Slice(pods.Items, func(i, j int) bool {
		return pods.Items[i].Name < pods.Items[j].Name
	})

	for _, pod := range pods.Items {
		// Ignore pods that are already terminating
		if isTerminating(&pod) {
			continue
		}

		if !isPodOnLatestVersion(&pod, updateRevision) && !isRunningAndReady(&pod) {
			dfi.log.Info("deleting failed to start pod", "pod", pod.Name)
			if err := dfi.deletePod(ctx, &pod); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to delete pod: %w", err)
			}

			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		ready, readyErr := dfi.isPodReady(ctx, &pod)
		if readyErr != nil {
			return ctrl.Result{}, fmt.Errorf("failed to verify pod readiness: %w", readyErr)
		}

		if !ready {
			dfi.log.Info("waiting for pod to finish startup", "pod", pod.Name)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		if !roleExists(&pod) {
			dfi.log.Info("waiting for pod to be assigned a role", "pod", pod.Name)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}

	return ctrl.Result{}, nil
}

// verifyUpdatedReplicas checks whether the updated replicas are in a stable state.
func (dfi *DragonflyInstance) verifyUpdatedReplicas(ctx context.Context, replicas *corev1.PodList, updateRevision string) (ctrl.Result, error) {
	for _, replica := range replicas.Items {
		if isPodOnLatestVersion(&replica, updateRevision) {
			dfi.log.Info("new replica found. checking if replica had a full sync", "pod", replica.Name)

			ok, err := dfi.isReplicaStable(ctx, &replica)
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to check if replica is stable: %w", err)
			}

			if dfi.df.Spec.EnableReplicationReadinessGate {
				if patchErr := dfi.patchReplicationReadyCondition(ctx, &replica, ok); patchErr != nil {
					return ctrl.Result{}, fmt.Errorf("failed to patch replication ready condition: %w", patchErr)
				}
			}

			if !ok {
				dfi.log.Info("not all new replicas are in stable status yet", "pod", replica.Name, "reason", err)
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}

			dfi.log.Info("replica is in stable state", "pod", replica.Name)
		}
	}

	return ctrl.Result{}, nil
}

// updateReplicas updates the replicas to the latest version
func (dfi *DragonflyInstance) updateReplicas(ctx context.Context, replicas *corev1.PodList, updateRevision string) (ctrl.Result, error) {
	_, err := dfi.getMaster(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get master before deleting replica: %w", err)
	}

	// Sort replicas by name to ensure deterministic deletion order across concurrent reconciles.
	// This prevents a race condition where multiple reconciles could delete different pods simultaneously.
	sort.Slice(replicas.Items, func(i, j int) bool {
		return replicas.Items[i].Name < replicas.Items[j].Name
	})

	// Check if any replica is already terminating.
	// We want to delete only 1 replica at a time to ensure we have enough replicas for master failover.
	for _, replica := range replicas.Items {
		if isTerminating(&replica) {
			dfi.log.Info("waiting for replica to terminate", "pod", replica.Name)
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}

	for _, replica := range replicas.Items {
		if !isPodOnLatestVersion(&replica, updateRevision) {
			dfi.log.Info("deleting replica", "pod", replica.Name)
			dfi.eventRecorder.Event(dfi.df, corev1.EventTypeNormal, "Rollout", "Deleting replica")
			if err := dfi.deletePod(ctx, &replica); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to delete pod: %w", err)
			}

			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}

	return ctrl.Result{}, nil
}

// updatedMaster updates the master to the latest version
func (dfi *DragonflyInstance) updatedMaster(ctx context.Context, oldMaster *corev1.Pod, replicas *corev1.PodList, updateRevision string) error {
	if len(replicas.Items) > 0 {
		newMaster, err := getUpdatedReplica(replicas, updateRevision)
		if err != nil {
			return fmt.Errorf("failed to get updated replica: %w", err)
		}

		if err = dfi.replTakeover(ctx, newMaster, oldMaster); err != nil {
			return fmt.Errorf("failed to update master: %w", err)
		}

		for _, replica := range replicas.Items {
			if replica.Name == newMaster.Name {
				continue
			}

			ready, readyErr := dfi.isPodReady(ctx, &replica)
			if readyErr != nil {
				return fmt.Errorf("failed to verify replica readiness: %w", readyErr)
			}

			if ready {
				dfi.log.Info("configuring pod as replica to the right master", "pod", replica.Name)
				if err = dfi.configureReplica(ctx, &replica, newMaster.Status.PodIP); err != nil {
					return fmt.Errorf("failed to configure pod as replica: %w", err)
				}
			}
		}
	} else {
		// delete the old master, so that it gets recreated with the new version
		dfi.log.Info("no replicas found to run REPLTAKEOVER on. deleting master", "pod", oldMaster.Name)
		if err := dfi.deletePod(ctx, oldMaster); err != nil {
			return fmt.Errorf("failed to delete pod: %w", err)
		}
	}

	return nil
}

// takeOverFromTerminatingMaster hands the master role to the most caught-up stable
// replica with REPLTAKEOVER when the labeled master is terminating but still serves
// as master, as during a node drain. REPLTAKEOVER locks the old master and waits until
// the replica has applied its whole journal, so writes the old master acknowledged
// survive, unlike SLAVE OF NO ONE on a replica that may lag. It returns false without
// an error when no master is left to hand over from, for example after a node loss.
// When it does not take over although the terminating master answered as master, it
// returns that master, so the caller can fence it before promoting a replica. Once
// REPLTAKEOVER succeeded it returns true, with an error if the metadata update after
// it failed; the caller must then retry rather than elect another master.
func (dfi *DragonflyInstance) takeOverFromTerminatingMaster(ctx context.Context) (bool, *corev1.Pod, error) {
	pods, err := dfi.getPods(ctx)
	if err != nil {
		return false, nil, fmt.Errorf("failed to list dragonfly pods: %w", err)
	}

	var oldMaster *corev1.Pod
	var replicas []corev1.Pod
	for i := range pods.Items {
		pod := &pods.Items[i]
		switch {
		case isMaster(pod) && isTerminating(pod) && pod.Status.PodIP != "":
			oldMaster = pod
		case isReplica(pod) && !isTerminating(pod):
			replicas = append(replicas, *pod)
		}
	}
	if oldMaster == nil || len(replicas) == 0 {
		return false, nil, nil
	}

	if !dfi.servesAsMaster(ctx, oldMaster) {
		dfi.log.Info("terminating master does not serve as master, nothing to take over", "pod", oldMaster.Name)
		return false, nil, nil
	}

	newMaster := selectMasterCandidate(replicas, func(pod *corev1.Pod) bool {
		if ready, err := dfi.isPodReady(ctx, pod); err != nil || !ready {
			return false
		}
		if stable, err := dfi.isReplicaStable(ctx, pod); err != nil || !stable {
			return false
		}
		following, err := dfi.followsLive(ctx, pod, oldMaster.Status.PodIP)
		return err == nil && following
	}, func(pod *corev1.Pod) MasterCandidate {
		return dfi.getMasterCandidate(ctx, pod)
	})
	if newMaster == nil {
		dfi.log.Info("no stable replica follows the terminating master", "pod", oldMaster.Name)
		return false, oldMaster, nil
	}

	if !dfi.stillEligible(ctx, newMaster) {
		return false, nil, errCandidateGone
	}
	if err = dfi.markPromoting(ctx, newMaster, oldMaster.Name); err != nil {
		return false, oldMaster, err
	}
	dfi.log.Info("master is terminating, handing over with REPLTAKEOVER", "master", oldMaster.Name, "replica", newMaster.Name)
	if err = dfi.runReplTakeover(ctx, newMaster); err != nil {
		return false, oldMaster, err
	}

	// newMaster holds the role from here on. A failure below only leaves metadata behind,
	// which the next reconcile repairs by adopting newMaster (findPromotedReplica).
	return true, nil, dfi.completeHandover(ctx, newMaster, oldMaster)
}

// errCandidateGone means the pod chosen for promotion started terminating or was
// removed before the operator promoted it.
var errCandidateGone = errors.New("the chosen master candidate is terminating or gone")

// stillEligible re-reads pod right before its promotion and reports whether it still
// exists and is not terminating. The pod lists the candidate was chosen from can be
// seconds old by then.
func (dfi *DragonflyInstance) stillEligible(ctx context.Context, pod *corev1.Pod) bool {
	var current corev1.Pod
	if err := dfi.client.Get(ctx, client.ObjectKeyFromObject(pod), &current); err != nil {
		dfi.log.Info("failed to re-read the master candidate", "pod", pod.Name, "error", err)
		return false
	}
	if current.UID != pod.UID || isTerminating(&current) {
		dfi.log.Info("master candidate is terminating or was replaced", "pod", pod.Name)
		return false
	}
	return true
}

// followsLive reports whether the replica on pod streams from masterIP right now,
// by its own INFO replication rather than the operator's labels or annotations,
// which can be stale. REPLTAKEOVER hands over from the replica's actual master.
func (dfi *DragonflyInstance) followsLive(ctx context.Context, pod *corev1.Pod, masterIP string) (bool, error) {
	info, err := dfi.getRedisClient(pod.Status.PodIP).Info(ctx, "replication").Result()
	if err != nil {
		return false, err
	}
	data := parseInfoToMap(info)
	host := net.ParseIP(sanitizeIp(data["master_host"]))
	return data["role"] != resources.Master &&
		host != nil && host.Equal(net.ParseIP(sanitizeIp(masterIP))) &&
		data["master_port"] == strconv.Itoa(resources.DragonflyAdminPort) &&
		data["master_link_status"] == "up", nil
}

// fenceTerminatingMaster shuts down a terminating master that still serves as master,
// right before the operator promotes a replica with SLAVE OF NO ONE. Without it, the
// old master keeps acknowledging writes on its open client connections until kubelet
// sends SIGTERM after the preStop delay, and the promoted replica never sees them.
// SHUTDOWN closes every client connection before Dragonfly saves its snapshot and
// exits, so no write is acknowledged after the reply. REPLICAOF is not an option
// before the promotion, because Dragonfly refuses to replicate from a replica, and
// CLIENT PAUSE WRITE only delays the writes until the pause ends. Writes the old
// master acknowledged before the fence but had not streamed to the replica are still
// lost; that is the cost of promoting without REPLTAKEOVER.
//
// It returns nil only once the old master no longer answers as master: the connection
// is refused, the probe times out or it reports another role.
func (dfi *DragonflyInstance) fenceTerminatingMaster(ctx context.Context, pod *corev1.Pod) error {
	if !dfi.servesAsMaster(ctx, pod) {
		dfi.log.Info("terminating master no longer serves as master, no fence needed", "pod", pod.Name)
		return nil
	}

	dfi.log.Info("shutting down the terminating master before promoting a replica", "pod", pod.Name)
	shutdownCtx, cancel := context.WithTimeout(ctx, terminatingMasterProbeTimeout)
	// go-redis's Shutdown reports an OK reply as an error, so send the command raw.
	resp, err := dfi.getRedisClient(pod.Status.PodIP).Do(shutdownCtx, "shutdown").Result()
	cancel()
	if err != nil && !isConnectionClosed(err) {
		dfi.log.Info("SHUTDOWN on the terminating master failed", "pod", pod.Name, "error", err)
	} else if err == nil && resp != "OK" {
		dfi.log.Info("SHUTDOWN on the terminating master did not reply OK", "pod", pod.Name, "response", resp)
	}

	// The reply can arrive before Dragonfly closes its listeners, so confirm the stop.
	deadline := time.Now().Add(fenceConfirmWindow)
	for dfi.servesAsMaster(ctx, pod) {
		if time.Now().After(deadline) {
			return fmt.Errorf("terminating master %s still serves as master after SHUTDOWN", pod.Name)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(fenceConfirmWindow / 10):
		}
	}
	return nil
}

// servesAsMaster reports whether pod answers a role probe as master within
// terminatingMasterProbeTimeout.
func (dfi *DragonflyInstance) servesAsMaster(ctx context.Context, pod *corev1.Pod) bool {
	probeCtx, cancel := context.WithTimeout(ctx, terminatingMasterProbeTimeout)
	defer cancel()
	role, err := dfi.getRedisRole(probeCtx, pod)
	return err == nil && role == resources.Master
}

// isConnectionClosed reports whether err means the server closed the connection,
// which is how a SHUTDOWN can end before its reply arrives.
func isConnectionClosed(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, net.ErrClosed)
}

// replTakeover runs the replTakeOver on the given replica pod
func (dfi *DragonflyInstance) replTakeover(ctx context.Context, newMaster *corev1.Pod, oldMaster *corev1.Pod) error {
	if err := dfi.runReplTakeover(ctx, newMaster); err != nil {
		return err
	}

	if err := dfi.labelAsMaster(ctx, newMaster); err != nil {
		return err
	}

	// delete the old master, so that it gets recreated with the new version
	dfi.log.Info("deleting master", "pod", oldMaster.Name)
	if err := dfi.deletePod(ctx, oldMaster); err != nil {
		return fmt.Errorf("failed to delete pod: %w", err)
	}

	return nil
}

// runReplTakeover runs REPLTAKEOVER on the given replica pod, which makes it master
// once its master has handed over its whole journal.
func (dfi *DragonflyInstance) runReplTakeover(ctx context.Context, newMaster *corev1.Pod) error {
	dfi.log.Info("running REPLTAKEOVER on replica", "pod", newMaster.Name)

	// REPLTAKEOVER takes its timeout in seconds.
	timeoutSeconds := strconv.Itoa(int(replTakeoverTimeout.Seconds()))
	resp, err := dfi.getRedisClient(newMaster.Status.PodIP).Do(ctx, "repltakeover", timeoutSeconds).Result()
	if err != nil {
		return fmt.Errorf("error running REPLTAKEOVER command: %w", err)
	}

	if resp != "OK" {
		return fmt.Errorf("response of `REPLTAKEOVER` on replica is not OK: %s", resp)
	}

	return nil
}

func (dfi *DragonflyInstance) getRedisRole(ctx context.Context, pod *corev1.Pod) (string, error) {
	if pod.Status.PodIP == "" {
		return "", fmt.Errorf("pod IP not available for %s", pod.Name)
	}
	redisClient := dfi.getRedisClient(pod.Status.PodIP)

	resp, err := redisClient.Info(ctx, "replication").Result()
	if err != nil {
		return "", err
	}

	for _, line := range strings.Split(resp, "\n") {
		if strings.HasPrefix(line, "role:") {
			role := strings.Trim(strings.Split(line, ":")[1], "\r")
			return strings.TrimSpace(role), nil
		}
	}
	return "", fmt.Errorf("role not found in replication info for pod %s", pod.Name)
}

// getMasterCandidate returns election metadata for the given pod by checking
// its role label and querying slave_repl_offset from INFO replication.
func (dfi *DragonflyInstance) getMasterCandidate(ctx context.Context, pod *corev1.Pod) MasterCandidate {
	c := MasterCandidate{Pod: pod, IsReplica: isReplica(pod)}
	if pod.Status.PodIP == "" {
		return c
	}
	info, err := dfi.getRedisClient(pod.Status.PodIP).Info(ctx, "replication").Result()
	if err != nil {
		return c
	}
	data := parseInfoToMap(info)
	if offsetStr, ok := data["slave_repl_offset"]; ok && offsetStr != "" {
		if offset, err := strconv.ParseInt(offsetStr, 10, 64); err == nil {
			c.Offset = offset
		}
	}
	return c
}
