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
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	dfv1alpha1 "github.com/dragonflydb/dragonfly-operator/api/v1alpha1"
	"github.com/dragonflydb/dragonfly-operator/internal/resources"
	"github.com/go-logr/logr"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestCopyDesiredPayload_ConfigMapDataUpdated(t *testing.T) {
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "df-liveness", Namespace: "default"},
		Data:       map[string]string{"liveness-check.sh": "echo old"},
	}
	desired := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "df-liveness", Namespace: "default"},
		Data:       map[string]string{"liveness-check.sh": "echo new"},
	}

	copyDesiredPayload(desired, existing)

	assert.Equal(t, "echo new", existing.Data["liveness-check.sh"],
		"ConfigMap.Data must be copied from desired into existing so client.Patch sends the update")
}

func TestCopyDesiredPayload_ConfigMapBinaryDataUpdated(t *testing.T) {
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "df-bin", Namespace: "default"},
		BinaryData: map[string][]byte{"k": []byte("old")},
	}
	desired := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "df-bin", Namespace: "default"},
		BinaryData: map[string][]byte{"k": []byte("new")},
	}

	copyDesiredPayload(desired, existing)

	assert.Equal(t, []byte("new"), existing.BinaryData["k"])
}

func TestPodManagementPolicyOrDefault(t *testing.T) {
	assert.Equal(t, appsv1.OrderedReadyPodManagement, podManagementPolicyOrDefault(""))
	assert.Equal(t, appsv1.OrderedReadyPodManagement, podManagementPolicyOrDefault(appsv1.OrderedReadyPodManagement))
	assert.Equal(t, appsv1.ParallelPodManagement, podManagementPolicyOrDefault(appsv1.ParallelPodManagement))
}

func TestCopyDesiredPayload_StatefulSetSpecUpdated(t *testing.T) {
	one, three := int32(1), int32(3)
	existing := &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: &one}}
	desired := &appsv1.StatefulSet{Spec: appsv1.StatefulSetSpec{Replicas: &three}}

	copyDesiredPayload(desired, existing)

	assert.NotNil(t, existing.Spec.Replicas)
	assert.Equal(t, int32(3), *existing.Spec.Replicas,
		"reflection path must still copy .Spec for typed resources after the ConfigMap branch was added")
}

func TestResourceSpecsEqual_ConfigMapDataDiffers(t *testing.T) {
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cm"},
		Data:       map[string]string{"k": "old"},
	}
	desired := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cm"},
		Data:       map[string]string{"k": "new"},
	}

	assert.False(t, resourceSpecsEqual(desired, existing),
		"ConfigMaps with differing Data must be detected as unequal so reconcile reaches the patch path")
}

func TestResourceSpecsEqual_ConfigMapDataEqual(t *testing.T) {
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cm"},
		Data:       map[string]string{"k": "v"},
	}
	desired := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "cm"},
		Data:       map[string]string{"k": "v"},
	}

	assert.True(t, resourceSpecsEqual(desired, existing))
}

// TestReconcileAnnotationsLabelsRemoved verifies that annotations/labels removed
// from the desired spec are dropped from the live object instead of lingering.
// The update path sets existing annotations/labels directly from desired, so a
// key present only on the live object must be gone after sync.
func TestReconcileAnnotationsLabelsRemoved(t *testing.T) {
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "df-liveness",
			Namespace:   "default",
			Annotations: map[string]string{"old.io/keep": "1", "removed.io/stale": "x"},
			Labels:      map[string]string{"app": "df", "removed.io/stale": "y"},
		},
		Data: map[string]string{"liveness-check.sh": "echo old"},
	}
	desired := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:        "df-liveness",
			Namespace:   "default",
			Annotations: map[string]string{"old.io/keep": "1"},
			Labels:      map[string]string{"app": "df"},
		},
		Data: map[string]string{"liveness-check.sh": "echo new"},
	}

	// Mirror the update path in reconcileResources: annotations/labels come
	// straight from desired, then payload is copied from desired.
	existing.SetAnnotations(desired.GetAnnotations())
	existing.SetLabels(desired.GetLabels())
	copyDesiredPayload(desired, existing)

	assert.NotContains(t, existing.GetAnnotations(), "removed.io/stale",
		"annotations removed from the spec must not persist on the live object")
	assert.NotContains(t, existing.GetLabels(), "removed.io/stale",
		"labels removed from the spec must not persist on the live object")
	assert.Equal(t, "echo new", existing.Data["liveness-check.sh"])
}

// TestReconcileResources_PreservesLoadBalancerClass runs the real reconcile path
// against a fake client. A webhook (e.g. AWS Load Balancer Controller) sets
// spec.loadBalancerClass on the live Service; the next reconcile must not patch
// it back to null, since the field is immutable and the API server would reject it.
func TestReconcileResources_PreservesLoadBalancerClass(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, dfv1alpha1.AddToScheme(scheme))

	df := &dfv1alpha1.Dragonfly{
		ObjectMeta: metav1.ObjectMeta{Name: "df", Namespace: "default", UID: "uid"},
		Spec: dfv1alpha1.DragonflySpec{
			Replicas:    1,
			ServiceSpec: &dfv1alpha1.ServiceSpec{Type: corev1.ServiceTypeLoadBalancer},
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(df).WithStatusSubresource(df).Build()
	dfi := &DragonflyInstance{
		df:                    df,
		client:                c,
		log:                   logr.Discard(),
		scheme:                scheme,
		eventRecorder:         record.NewFakeRecorder(10),
		defaultDragonflyImage: "dragonfly:test",
	}

	require.NoError(t, dfi.reconcileResources(ctx))

	// Simulate the mutating webhook setting the class on the live Service.
	var svc corev1.Service
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "df"}, &svc))
	nlb := "service.k8s.aws/nlb"
	svc.Spec.LoadBalancerClass = &nlb
	// Simulate externalTrafficPolicy set to Local externally, with the
	// API server allocating a healthCheckNodePort.
	svc.Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
	svc.Spec.HealthCheckNodePort = 32000
	require.NoError(t, c.Update(ctx, &svc))

	require.NoError(t, dfi.reconcileResources(ctx))

	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "df"}, &svc))
	assert.Equal(t, &nlb, svc.Spec.LoadBalancerClass,
		"webhook-set loadBalancerClass must be preserved to avoid patching an immutable field to null")
	assert.Equal(t, corev1.ServiceExternalTrafficPolicyLocal, svc.Spec.ExternalTrafficPolicy,
		"externally-set externalTrafficPolicy must be preserved")
	assert.Equal(t, int32(32000), svc.Spec.HealthCheckNodePort,
		"healthCheckNodePort must be preserved while externalTrafficPolicy is Local")
}

// TestReconcileResources_PreservesPodManagementPolicy runs the real reconcile path.
// podManagementPolicy is immutable, so a later spec change must leave the live
// StatefulSet policy in place and record a warning. An omitted spec matches the
// Kubernetes default of OrderedReady and must not warn.
func TestReconcileResources_PreservesPodManagementPolicy(t *testing.T) {
	ctx := context.Background()

	t.Run("mismatch leaves live policy and warns", func(t *testing.T) {
		df := &dfv1alpha1.Dragonfly{
			ObjectMeta: metav1.ObjectMeta{Name: "df", Namespace: "default", UID: "uid"},
			Spec: dfv1alpha1.DragonflySpec{
				Replicas:            1,
				PodManagementPolicy: string(appsv1.ParallelPodManagement),
			},
		}
		c, recorder, dfi := newReconcileFixture(t, df)
		require.NoError(t, dfi.reconcileResources(ctx))
		drainEvents(recorder)

		df.Spec.PodManagementPolicy = string(appsv1.OrderedReadyPodManagement)
		require.NoError(t, dfi.reconcileResources(ctx))

		var sts appsv1.StatefulSet
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "df"}, &sts))
		assert.Equal(t, appsv1.ParallelPodManagement, sts.Spec.PodManagementPolicy,
			"a spec change must not rewrite the immutable live policy")
		assert.Contains(t, drainEvents(recorder),
			"Warning ImmutableField PodManagementPolicy change ignored: delete and recreate the Dragonfly instance to apply it")
	})

	t.Run("omitted policy matches live OrderedReady without warning", func(t *testing.T) {
		df := &dfv1alpha1.Dragonfly{
			ObjectMeta: metav1.ObjectMeta{Name: "df", Namespace: "default", UID: "uid"},
			Spec:       dfv1alpha1.DragonflySpec{Replicas: 1},
		}
		c, recorder, dfi := newReconcileFixture(t, df)
		require.NoError(t, dfi.reconcileResources(ctx))

		// The apiserver defaults an empty policy to OrderedReady on the live object.
		var sts appsv1.StatefulSet
		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "df"}, &sts))
		sts.Spec.PodManagementPolicy = appsv1.OrderedReadyPodManagement
		require.NoError(t, c.Update(ctx, &sts))
		drainEvents(recorder)

		require.NoError(t, dfi.reconcileResources(ctx))

		require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: "default", Name: "df"}, &sts))
		assert.Equal(t, appsv1.OrderedReadyPodManagement, sts.Spec.PodManagementPolicy)
		for _, event := range drainEvents(recorder) {
			assert.NotContains(t, event, "PodManagementPolicy")
		}
	})
}

func TestReconcileResources_PdbFollowsSpec(t *testing.T) {
	ctx := context.Background()
	key := client.ObjectKey{Namespace: "default", Name: "df"}
	pdbExists := func(c client.Client) bool {
		err := c.Get(ctx, key, &policyv1.PodDisruptionBudget{})
		if apierrors.IsNotFound(err) {
			return false
		}
		require.NoError(t, err)
		return true
	}

	df := &dfv1alpha1.Dragonfly{
		ObjectMeta: metav1.ObjectMeta{Name: "df", Namespace: "default", UID: "uid"},
		Spec:       dfv1alpha1.DragonflySpec{Replicas: 3},
	}
	c, _, dfi := newReconcileFixture(t, df)

	require.NoError(t, dfi.reconcileResources(ctx))
	assert.True(t, pdbExists(c), "replicas > 1 with spec.pdb unset keeps the PDB")

	// Reconciling again must not delete the PDB it manages.
	require.NoError(t, dfi.reconcileResources(ctx))
	assert.True(t, pdbExists(c), "a second reconcile keeps the PDB")

	disabled := false
	df.Spec.Pdb = &dfv1alpha1.PdbSpec{Enabled: &disabled}
	require.NoError(t, dfi.reconcileResources(ctx))
	assert.False(t, pdbExists(c), "turning spec.pdb.enabled off deletes the existing PDB")

	// Deleting an already-absent PDB is not an error.
	require.NoError(t, dfi.reconcileResources(ctx))
	assert.False(t, pdbExists(c))

	enabled := true
	df.Spec.Pdb.Enabled = &enabled
	require.NoError(t, dfi.reconcileResources(ctx))
	assert.True(t, pdbExists(c), "turning it back on recreates the PDB")

	df.Spec.Replicas = 1
	require.NoError(t, dfi.reconcileResources(ctx))
	assert.False(t, pdbExists(c), "scaling to one replica deletes the PDB, as before")
}

func newReconcileFixture(t *testing.T, df *dfv1alpha1.Dragonfly) (client.Client, *record.FakeRecorder, *DragonflyInstance) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, dfv1alpha1.AddToScheme(scheme))

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(df).WithStatusSubresource(df).Build()
	recorder := record.NewFakeRecorder(10)
	dfi := &DragonflyInstance{
		df:                    df,
		client:                c,
		log:                   logr.Discard(),
		scheme:                scheme,
		eventRecorder:         recorder,
		defaultDragonflyImage: "dragonfly:test",
	}
	return c, recorder, dfi
}

func drainEvents(recorder *record.FakeRecorder) []string {
	var events []string
	for {
		select {
		case event := <-recorder.Events:
			events = append(events, event)
		default:
			return events
		}
	}
}

// fakeTakeoverServer answers RESP commands with +OK and records the arguments
// of REPLTAKEOVER. INFO is answered with the given payload. HELLO is rejected
// so the client falls back to RESP2.
func fakeTakeoverServer(t *testing.T, info string) (string, <-chan []string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })

	takeovers := make(chan []string, 1)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					args, err := readRESPArray(r)
					if err != nil {
						return
					}
					switch strings.ToUpper(args[0]) {
					case "HELLO":
						_, err = conn.Write([]byte("-ERR unknown command\r\n"))
					case "INFO":
						_, err = fmt.Fprintf(conn, "$%d\r\n%s\r\n", len(info), info)
					case "REPLTAKEOVER":
						takeovers <- args[1:]
						_, err = conn.Write([]byte("+OK\r\n"))
					default:
						_, err = conn.Write([]byte("+OK\r\n"))
					}
					if err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String(), takeovers
}

func readRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "*")))
	if err != nil {
		return nil, err
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		if _, err := r.ReadString('\n'); err != nil {
			return nil, err
		}
		arg, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		args = append(args, strings.TrimSuffix(arg, "\r\n"))
	}
	return args, nil
}

// TestReplTakeover_TimeoutShorterThanReadTimeout guards against REPLTAKEOVER
// keeping the old master locked down after the operator's client has already
// timed out. The REPLTAKEOVER timeout is in seconds and must be shorter than
// the client read timeout.
func TestReplTakeover_TimeoutShorterThanReadTimeout(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	require.NoError(t, dfv1alpha1.AddToScheme(scheme))

	df := &dfv1alpha1.Dragonfly{
		ObjectMeta: metav1.ObjectMeta{Name: "df", Namespace: "default"},
	}
	newMaster := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "df-1", Namespace: "default", Labels: map[string]string{}},
		Status:     corev1.PodStatus{PodIP: "10.0.0.2"},
	}
	oldMaster := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "df-0", Namespace: "default"},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1"},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(df, newMaster, oldMaster).Build()
	dfi := &DragonflyInstance{
		df:            df,
		client:        c,
		log:           logr.Discard(),
		scheme:        scheme,
		eventRecorder: record.NewFakeRecorder(10),
	}
	defer dfi.Close()

	readTimeout := dfi.getRedisClient("10.0.0.3").Options().ReadTimeout

	addr, takeovers := fakeTakeoverServer(t, "")
	dfi.redisClients[newMaster.Status.PodIP] = redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1})

	require.NoError(t, dfi.replTakeover(ctx, newMaster, oldMaster))

	args := <-takeovers
	require.Len(t, args, 1)
	timeoutSeconds, err := strconv.Atoi(args[0])
	require.NoError(t, err)
	assert.Positive(t, timeoutSeconds)
	assert.Less(t, time.Duration(timeoutSeconds)*time.Second, readTimeout,
		"REPLTAKEOVER timeout (seconds) must be shorter than the client read timeout")
}

// TestCheckReplicaRole covers the master_host comparison in checkReplicaRole.
// An IPv6 master address carries colons of its own, so a line split on every
// colon leaves only the first group and the replica reads as misconfigured
// even when it is attached to the right master.
func TestCheckReplicaRole(t *testing.T) {
	const ipv6Master = "fd00:10:244::5"

	tests := []struct {
		name       string
		role       string
		masterHost string
		expected   string
		annotation string
		want       bool
	}{
		{
			name:       "ipv6 master host matches the expected master",
			role:       resources.Replica,
			masterHost: ipv6Master,
			expected:   ipv6Master,
			want:       true,
		},
		{
			name:       "ipv4 master host matches the expected master",
			role:       resources.Replica,
			masterHost: "10.244.0.5",
			expected:   "10.244.0.5",
			want:       true,
		},
		{
			name:       "ipv6 replica is attached to a different master",
			role:       resources.Replica,
			masterHost: "fd00:10:244::9",
			expected:   ipv6Master,
			want:       false,
		},
		{
			name:     "pod reports the master role",
			role:     resources.Master,
			expected: ipv6Master,
			want:     false,
		},
		{
			name:       "mismatching master host is still covered by the annotation",
			role:       resources.Replica,
			masterHost: "fd00:10:244::9",
			expected:   ipv6Master,
			annotation: ipv6Master,
			want:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := "# Replication\r\nrole:" + tt.role + "\r\n"
			if tt.masterHost != "" {
				info += "master_host:" + tt.masterHost + "\r\n" +
					"master_port:6379\r\nmaster_link_status:up\r\n"
			}

			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:        "df-1",
					Namespace:   "default",
					Labels:      map[string]string{},
					Annotations: map[string]string{},
				},
				Status: corev1.PodStatus{PodIP: "fd00:10:244::6"},
			}
			if tt.annotation != "" {
				pod.Annotations[resources.MasterIpAnnotationKey] = tt.annotation
			}

			addr, _ := fakeTakeoverServer(t, info)
			dfi := &DragonflyInstance{
				log: logr.Discard(),
				redisClients: map[string]*redis.Client{
					pod.Status.PodIP: redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1}),
				},
			}
			defer dfi.Close()

			got, err := dfi.checkReplicaRole(context.Background(), pod, tt.expected)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

// TestDeletePod_UIDPrecondition guards against a stale pod object deleting a
// pod that has since been recreated under the same name.
func TestDeletePod_UIDPrecondition(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))

	key := client.ObjectKey{Name: "df-0", Namespace: "default"}
	current := &corev1.Pod{
		Name: key.Name, Namespace: key.Namespace, UID: "new-uid",
	}
	// The fake client does not enforce UID preconditions, so emulate the API server.
	enforceUID := interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			delOpts := (&client.DeleteOptions{}).ApplyOptions(opts)
			if delOpts.Preconditions != nil && delOpts.Preconditions.UID != nil {
				var existing corev1.Pod
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &existing); err != nil {
					return err
				}
				if existing.UID != *delOpts.Preconditions.UID {
					return apierrors.NewConflict(corev1.Resource("pods"), obj.GetName(), errors.New("uid precondition failed"))
				}
			}
			return c.Delete(ctx, obj, opts...)
		},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(current).WithInterceptorFuncs(enforceUID).Build()
	dfi := &DragonflyInstance{client: c, log: logr.Discard()}

	stale := current.DeepCopy()
	stale.UID = "old-uid"
	require.NoError(t, dfi.deletePod(ctx, stale))
	require.NoError(t, c.Get(ctx, key, &corev1.Pod{}), "a recreated pod must not be deleted through a stale object")

	require.NoError(t, dfi.deletePod(ctx, current))
	assert.True(t, apierrors.IsNotFound(c.Get(ctx, key, &corev1.Pod{})))

	require.NoError(t, dfi.deletePod(ctx, current), "deleting an already deleted pod is not an error")
}

// fakeSnapshotCronServer keeps a snapshot_cron value that CONFIG GET returns
// and CONFIG SET replaces. HELLO is rejected so the client falls back to RESP2.
func fakeSnapshotCronServer(t *testing.T, addr, cron string) func() string {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { ln.Close() })

	var mu sync.Mutex
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				r := bufio.NewReader(conn)
				for {
					args, err := readRESPArray(r)
					if err != nil {
						return
					}
					command := strings.ToLower(strings.Join(args[:min(len(args), 2)], " "))
					mu.Lock()
					switch {
					case command == "hello" || strings.HasPrefix(command, "hello "):
						_, err = conn.Write([]byte("-ERR unknown command\r\n"))
					case command == "config get" && len(args) == 3 && args[2] == "snapshot_cron":
						_, err = fmt.Fprintf(conn, "*2\r\n$13\r\nsnapshot_cron\r\n$%d\r\n%s\r\n", len(cron), cron)
					case command == "config set" && len(args) == 4 && args[2] == "snapshot_cron":
						cron = args[3]
						_, err = conn.Write([]byte("+OK\r\n"))
					default:
						_, err = conn.Write([]byte("+OK\r\n"))
					}
					mu.Unlock()
					if err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return cron
	}
}

// TestReconcileSnapshotCron guards against spec.snapshot.enableOnMasterOnly
// only being applied when a pod changes role. Pods that keep their role must
// also follow a change of the field once the instance is reconciled. The
// reconciler dials each pod on the fixed admin port, so the IPv4 and IPv6
// loopback addresses stand in for the master and the replica.
func TestReconcileSnapshotCron(t *testing.T) {
	const schedule = "* * * * *"

	tests := []struct {
		name               string
		enableOnMasterOnly bool
		masterCron         string
		replicaCron        string
		wantMasterCron     string
		wantReplicaCron    string
	}{
		{
			name:               "enabling master only clears the replica schedule",
			enableOnMasterOnly: true,
			masterCron:         schedule,
			replicaCron:        schedule,
			wantMasterCron:     schedule,
			wantReplicaCron:    "",
		},
		{
			name:               "disabling master only restores the replica schedule",
			enableOnMasterOnly: false,
			masterCron:         schedule,
			replicaCron:        "",
			wantMasterCron:     schedule,
			wantReplicaCron:    schedule,
		},
		{
			name:               "master without a schedule gets it back",
			enableOnMasterOnly: true,
			masterCron:         "",
			replicaCron:        "",
			wantMasterCron:     schedule,
			wantReplicaCron:    "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			require.NoError(t, dfv1alpha1.AddToScheme(scheme))

			df := &dfv1alpha1.Dragonfly{
				ObjectMeta: metav1.ObjectMeta{Name: "df", Namespace: "default", UID: "uid"},
				Spec: dfv1alpha1.DragonflySpec{
					Replicas: 2,
					Snapshot: &dfv1alpha1.Snapshot{Cron: schedule, Dir: "/tmp", EnableOnMasterOnly: tt.enableOnMasterOnly},
				},
				Status: dfv1alpha1.DragonflyStatus{Phase: PhaseReady},
			}
			newPod := func(name, ip, role string) *corev1.Pod {
				return &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name: name, Namespace: df.Namespace,
						Labels: map[string]string{
							resources.DragonflyNameLabelKey:     df.Name,
							resources.KubernetesPartOfLabelKey:  resources.KubernetesPartOf,
							resources.KubernetesAppNameLabelKey: resources.KubernetesAppName,
							resources.RoleLabelKey:              role,
						},
					},
					Status: corev1.PodStatus{
						Phase:             corev1.PodRunning,
						PodIP:             ip,
						Conditions:        []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionTrue}},
						ContainerStatuses: []corev1.ContainerStatus{{Name: resources.DragonflyContainerName, Ready: true}},
					},
				}
			}
			const masterIP, replicaIP = "127.0.0.1", "::1"
			master := newPod("df-0", masterIP, resources.Master)
			replica := newPod("df-1", replicaIP, resources.Replica)

			port := strconv.Itoa(resources.DragonflyAdminPort)
			masterCron := fakeSnapshotCronServer(t, net.JoinHostPort(masterIP, port), tt.masterCron)
			replicaCron := fakeSnapshotCronServer(t, net.JoinHostPort(replicaIP, port), tt.replicaCron)

			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(df, master, replica).WithStatusSubresource(df).Build()
			r := &DragonflyReconciler{Reconciler: Reconciler{
				Client:                c,
				Scheme:                scheme,
				EventRecorder:         record.NewFakeRecorder(10),
				DefaultDragonflyImage: "dragonfly:test",
			}}

			result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(df)})
			require.NoError(t, err)
			assert.True(t, result.IsZero())
			assert.Equal(t, tt.wantMasterCron, masterCron())
			assert.Equal(t, tt.wantReplicaCron, replicaCron())
		})
	}
}
