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
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/dragonflydb/dragonfly-operator/internal/resources"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
)

const (
	PhaseResourcesCreated string = "ResourcesCreated"
	PhaseReady            string = "Ready"
	PhaseRollingUpdate    string = "RollingUpdate"
	PhaseConfiguring      string = "Configuring"
	PhaseNotReady         string = "NotReady"
	// PhaseReadyOld TODO: remove this in a future release.
	PhaseReadyOld string = "ready"
)

var (
	ErrNoMaster         = errors.New("no master found")
	ErrNoHealthyMaster  = errors.New("no healthy master found")
	ErrIncorrectMasters = errors.New("incorrect number of masters")
)

// isPodOnLatestVersion returns true if the given pod is on the updated revision of the given StatefulSet.
func isPodOnLatestVersion(pod *corev1.Pod, updateRevision string) bool {
	if podRevision, ok := pod.Labels[appsv1.StatefulSetRevisionLabel]; ok && podRevision == updateRevision {
		return true
	}

	return false
}

// getUpdatedReplica returns a replica pod that is on the latest version of the given StatefulSet.
func getUpdatedReplica(replicas *corev1.PodList, updateRevision string) (*corev1.Pod, error) {
	// Iterate over the replicas and find a replica which is on the latest version
	for _, replica := range replicas.Items {
		if isPodOnLatestVersion(&replica, updateRevision) {
			return &replica, nil
		}
	}

	return nil, fmt.Errorf("no replica pod found on latest version")
}

// roleExists returns true if the pod has a role label.
func roleExists(pod *corev1.Pod) bool {
	_, ok := pod.Labels[resources.RoleLabelKey]
	return ok
}

// isRunningAndReady returns true if the pod is running and ready
func isHealthy(pod *corev1.Pod) bool {
	return isRunningAndReady(pod) && !isTerminating(pod)
}

// isRunningAndReady checks if the pod is running and ready
func isRunningAndReady(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodRunning && isReady(pod)
}

// isReady returns true if the pod and the dragonfly container are ready.
// Uses ContainersReady instead of PodReady so the operator can act on pods
// whose custom readiness gates (e.g. dragonflydb.io/replication-ready) have
// not been satisfied yet. ContainersReady is set by the kubelet based solely
// on container readiness probes and is unaffected by readiness gates.
func isReady(pod *corev1.Pod) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.ContainersReady && c.Status == corev1.ConditionTrue && pod.Status.PodIP != "" {
			return isDragonflyContainerReady(pod.Status.ContainerStatuses)
		}
	}

	return false
}

// isDragonflyContainerReady returns true if the dragonfly container is ready.
func isDragonflyContainerReady(containerStatuses []corev1.ContainerStatus) bool {
	for _, cs := range containerStatuses {
		if cs.Name == resources.DragonflyContainerName {
			return cs.Ready
		}
	}

	return false
}

// dragonflyContainerID returns the ID of the pod's current dragonfly container,
// or an empty string when it is not known yet.
func dragonflyContainerID(pod *corev1.Pod) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == resources.DragonflyContainerName {
			return cs.ContainerID
		}
	}

	return ""
}

// isTerminating returns true if the pod is terminating.
func isTerminating(pod *corev1.Pod) bool {
	if !pod.DeletionTimestamp.IsZero() {
		return true
	}

	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue {
			return true
		}
	}

	return false
}

// terminatingSince returns when the pod started terminating: the start of its
// deletion grace period, or the time it became a disruption target.
func terminatingSince(pod *corev1.Pod) (time.Time, bool) {
	if !pod.DeletionTimestamp.IsZero() {
		start := pod.DeletionTimestamp.Time
		if pod.DeletionGracePeriodSeconds != nil {
			start = start.Add(-time.Duration(*pod.DeletionGracePeriodSeconds) * time.Second)
		}
		return start, true
	}

	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.DisruptionTarget && c.Status == corev1.ConditionTrue {
			return c.LastTransitionTime.Time, true
		}
	}

	return time.Time{}, false
}

// getGVK returns the GroupVersionKind of the given object.
func getGVK(obj client.Object, scheme *runtime.Scheme) schema.GroupVersionKind {
	gvk, err := apiutil.GVKForObject(obj, scheme)
	if err != nil {
		return schema.GroupVersionKind{Group: "Unknown", Version: "Unknown", Kind: "Unknown"}
	}
	return gvk
}

// needRollingUpdate returns true if the given pods require a rolling update.
func needRollingUpdate(pods *corev1.PodList, sts *appsv1.StatefulSet) bool {
	if sts.Status.UpdatedReplicas != sts.Status.Replicas {
		for _, pod := range pods.Items {
			if !isPodOnLatestVersion(&pod, sts.Status.UpdateRevision) {
				return true
			}
		}
	}

	return false
}

// getDragonflyName returns the dragonfly name from the pod labels
func getDragonflyName(pod *corev1.Pod) (string, error) {
	if name, ok := pod.Labels[resources.DragonflyNameLabelKey]; ok {
		return name, nil
	}

	return "", fmt.Errorf("can't find the `%s` label", resources.DragonflyNameLabelKey)
}

// isMaster returns true if the pod is a master
func isMaster(pod *corev1.Pod) bool {
	if role, ok := pod.Labels[resources.RoleLabelKey]; ok && role == resources.Master {
		return true
	}

	return false
}

// isReplica returns true if the pod is a replica
func isReplica(pod *corev1.Pod) bool {
	if role, ok := pod.Labels[resources.RoleLabelKey]; ok && role == resources.Replica {
		return true
	}

	return false
}

// isMasterError returns true if the error is related to the master.
func isMasterError(err error) bool {
	return errors.Is(err, ErrNoMaster) ||
		errors.Is(err, ErrNoHealthyMaster) ||
		errors.Is(err, ErrIncorrectMasters)
}

// isReplicationCancelledError checks if the error is a transient "replication cancelled" error from DragonflyDB.
// This typically happens when multiple SLAVE OF commands are sent concurrently to the same pod.
func isReplicationCancelledError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "replication cancelled")
}

// sanitizeIp removes surrounding brackets from IPv6 addresses.
func sanitizeIp(masterIp string) string {
	return strings.Trim(masterIp, "[]")
}

// getOrdinal returns the ordinal of the pod.
func getOrdinal(podName string) int {
	parts := strings.Split(podName, "-")
	if len(parts) < 2 {
		return math.MaxInt
	}
	ordinal, err := strconv.Atoi(parts[len(parts)-1])
	if err != nil {
		return math.MaxInt
	}
	return ordinal
}

// MasterCandidate holds replication metadata needed for master election.
type MasterCandidate struct {
	Pod       *corev1.Pod
	IsReplica bool  // true if pod has role=replica label (was actively replicating, has data)
	Offset    int64 // slave_repl_offset from INFO replication (0 if unavailable)
	// PromotedReplica is true for a configured replica that already reports
	// role:master in the INFO response used for ranking, i.e. the one the
	// preStop hook handed the master role to. It has no slave_repl_offset, so it
	// would otherwise lose to a lagging replica.
	PromotedReplica bool
}

// selectMasterCandidate deterministically selects the best master candidate.
//
// Selection priority (highest to lowest):
//  1. A replica that the preStop hook already promoted (see PromotedReplica)
//  2. Pods with role=replica label (they were actively replicating and have data)
//  3. Among replicas, highest slave_repl_offset (most up-to-date data)
//  4. Tie-break by lowest pod ordinal
//
// Pods without a replica role (e.g. a restarted master with no data) are only
// chosen when no ready replica exists.
func selectMasterCandidate(pods []corev1.Pod, isReady func(*corev1.Pod) bool, getCandidate func(*corev1.Pod) MasterCandidate) *corev1.Pod {
	var best *MasterCandidate

	for i := range pods {
		p := &pods[i]
		if !isReady(p) {
			continue
		}

		c := getCandidate(p)
		if best == nil || isBetterCandidate(&c, best) {
			best = &c
		}
	}
	if best == nil {
		return nil
	}
	return best.Pod
}

// isBetterCandidate returns true if candidate a is a better master choice than b.
func isBetterCandidate(a, b *MasterCandidate) bool {
	// Keep the replica the preStop hook promoted: demoting it loses the writes it synced.
	if a.PromotedReplica != b.PromotedReplica {
		return a.PromotedReplica
	}
	// Prefer replicas over non-replicas (replicas have data).
	if a.IsReplica != b.IsReplica {
		return a.IsReplica
	}
	// Among same role, prefer higher replication offset.
	if a.Offset != b.Offset {
		return a.Offset > b.Offset
	}
	// Tie-break by lowest ordinal.
	return getOrdinal(a.Pod.Name) < getOrdinal(b.Pod.Name)
}
