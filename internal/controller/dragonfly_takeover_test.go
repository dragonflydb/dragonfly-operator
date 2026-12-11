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
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	dfv1alpha1 "github.com/dragonflydb/dragonfly-operator/api/v1alpha1"
	"github.com/dragonflydb/dragonfly-operator/internal/resources"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const (
	testMasterIP   = "127.0.0.1"
	testReplicaIP  = "127.0.0.2"
	testReplica2IP = "127.0.0.3"
	testGoneIP     = "127.0.0.9"

	// testGracePeriodSeconds is the terminating master's grace period.
	testGracePeriodSeconds = 40
)

// A drained master keeps serving until it gets SIGTERM. The operator must hand
// over with REPLTAKEOVER, which waits for the replica to catch up, instead of
// SLAVE OF NO ONE, which drops the writes the replica has not applied yet.
func TestPodLifecycleTakesOverFromTerminatingMaster(t *testing.T) {
	dfs := newFakeCluster(t)
	master := dfs.master(testMasterIP)
	replica := dfs.replica(testReplicaIP, testMasterIP, true, 42)
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP})

	result, err := env.reconcile(t)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter)

	assert.Contains(t, replica.list(), "repltakeover 5")
	assert.NotContains(t, strings.Join(replica.list(), "\n"), "slaveof", "the replica must not be promoted without catching up")
	assert.NotContains(t, strings.Join(master.list(), "\n"), "slaveof")
	assert.NotContains(t, master.list(), "shutdown", "REPLTAKEOVER shuts the old master down itself")

	newMaster := env.pod(t, env.replicas[0])
	assert.Equal(t, resources.Master, newMaster.Labels[resources.RoleLabelKey])
	assert.Equal(t, testReplicaIP, newMaster.Annotations[resources.MasterIpAnnotationKey])
	require.NoError(t, env.c.Get(t.Context(), client.ObjectKeyFromObject(env.df), env.df))
	assert.Equal(t, PhaseReady, env.df.Status.Phase)
	assert.Contains(t, drainEvents(env.r.EventRecorder.(*record.FakeRecorder)), "Normal Replication Took over from the terminating master")
}

// Reconciles after a takeover keep the new master: no second REPLTAKEOVER and no
// promotion of the other replica.
func TestPodLifecycleRepeatedReconcilesAfterTakeover(t *testing.T) {
	dfs := newFakeCluster(t)
	dfs.master(testMasterIP)
	replica := dfs.replica(testReplicaIP, testMasterIP, true, 42)
	replica2 := dfs.replica(testReplica2IP, testMasterIP, true, 40)
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP, testReplica2IP})

	for range 3 {
		_, err := env.reconcile(t)
		require.NoError(t, err)
	}

	assert.Equal(t, 1, count(replica.list(), "repltakeover 5"))
	assert.NotContains(t, replica2.list(), "slaveof no one")
	assert.NotContains(t, replica2.list(), "repltakeover 5")
	assert.Contains(t, replica2.list(), "slaveof "+testReplicaIP+" 9999")
	assert.Equal(t, resources.Master, env.pod(t, env.replicas[0]).Labels[resources.RoleLabelKey])
	assert.Equal(t, resources.Replica, env.pod(t, env.replicas[1]).Labels[resources.RoleLabelKey])
}

// REPLTAKEOVER succeeded, but labelling the new master failed. The new master holds
// the role and the old one is gone, so another election would promote the other,
// stale replica. The operator retries and adopts the replica that took over.
func TestPodLifecycleTakeoverMetadataFailureDoesNotReelect(t *testing.T) {
	dfs := newFakeCluster(t)
	dfs.master(testMasterIP)
	replica := dfs.replica(testReplicaIP, testMasterIP, true, 42)
	replica2 := dfs.replica(testReplica2IP, testMasterIP, true, 40)
	var failed atomic.Bool
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP, testReplica2IP}, intercept(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if obj.GetName() == "df-1" && obj.GetLabels()[resources.RoleLabelKey] == resources.Master && failed.CompareAndSwap(false, true) {
				return errors.New("injected API error")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	}))

	result, err := env.reconcile(t)
	require.True(t, failed.Load())
	assert.True(t, err != nil || result.RequeueAfter > 0, "the failed handover must be retried")
	_, err = env.reconcile(t)
	require.NoError(t, err)

	assert.Equal(t, 1, count(replica.list(), "repltakeover 5"))
	assert.NotContains(t, replica.list(), "slaveof no one")
	assert.NotContains(t, replica2.list(), "slaveof no one", "a stale replica must not be promoted")
	assert.Contains(t, replica2.list(), "slaveof "+testReplicaIP+" 9999")
	assert.Equal(t, resources.Master, env.pod(t, env.replicas[0]).Labels[resources.RoleLabelKey])
}

// The operator restarted right after REPLTAKEOVER, before it labelled the new master.
// The old master is gone, and the other replica has the higher offset it last saw
// from the old master. The new operator must ask the pods for their role and adopt
// the replica that took over instead of electing the stale one.
func TestPodLifecycleAdoptsPromotedReplicaAfterRestart(t *testing.T) {
	for _, oldMasterPodGone := range []bool{false, true} {
		t.Run(fmt.Sprintf("old master pod gone=%v", oldMasterPodGone), func(t *testing.T) {
			dfs := newFakeCluster(t)
			newMaster := dfs.master(testReplicaIP)
			stale := dfs.replica(testReplica2IP, testGoneIP, false, 40)
			env := newTakeoverEnv(t, testGoneIP, []string{testReplicaIP, testReplica2IP})
			promoted := env.replicas[0]
			markPromoted(promoted, env.master.Name, 5*time.Second)
			require.NoError(t, env.c.Update(t.Context(), promoted))
			request := env.master
			if oldMasterPodGone {
				env.master.Finalizers = nil
				require.NoError(t, env.c.Update(t.Context(), env.master))
				request = env.replicas[1]
			}

			_, err := env.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(request)})
			require.NoError(t, err)

			assert.NotContains(t, stale.list(), "slaveof no one", "a stale replica must not be promoted")
			assert.NotContains(t, newMaster.list(), "slaveof no one")
			assert.Contains(t, stale.list(), "slaveof "+testReplicaIP+" 9999")
			adopted := env.pod(t, promoted)
			assert.Equal(t, resources.Master, adopted.Labels[resources.RoleLabelKey])
			assert.NotContains(t, adopted.Annotations, resources.PromotingFromAnnotationKey)
			assert.NotContains(t, adopted.Annotations, resources.PromotingContainerAnnotationKey)
			assert.NotContains(t, adopted.Annotations, resources.PromotingSinceAnnotationKey)
		})
	}
}

// A replica that restarted empty answers as master too, but it was never promoted.
// Without the promotion annotation it is not adopted, and the replica with data wins.
func TestPodLifecycleDoesNotAdoptUnpromotedMaster(t *testing.T) {
	dfs := newFakeCluster(t)
	restarted := dfs.master(testReplicaIP)
	withData := dfs.replica(testReplica2IP, testGoneIP, false, 40)
	env := newTakeoverEnv(t, testGoneIP, []string{testReplicaIP, testReplica2IP})

	_, err := env.reconcile(t)
	require.NoError(t, err)

	assert.Contains(t, withData.list(), "slaveof no one")
	assert.Contains(t, restarted.list(), "slaveof "+testReplica2IP+" 9999")
}

// A marked replica that restarted, possibly empty, answers as master too, but it is not
// the incarnation the operator promoted: its container was replaced, or its process
// started after the mark although the cached pod status still shows the old container.
// It is not adopted, and the replica with data wins the election.
func TestPodLifecycleDoesNotAdoptRestartedMarkedReplica(t *testing.T) {
	for _, tc := range []struct {
		name    string
		restart func(env *takeoverEnv, node *fakeDragonfly)
	}{
		{"container replaced", func(env *takeoverEnv, node *fakeDragonfly) {
			env.replicas[0].Status.ContainerStatuses[0].ContainerID = "containerd://df-1-restarted"
			require.NoError(t, env.c.Status().Update(t.Context(), env.replicas[0]))
		}},
		{"process restarted", func(env *takeoverEnv, node *fakeDragonfly) {
			node.set(func(d *fakeDragonfly) { d.startedAt = time.Now() })
		}},
		{"process restarted right after the mark", func(env *takeoverEnv, node *fakeDragonfly) {
			node.set(func(d *fakeDragonfly) { d.startedAt = time.Now().Add(-9 * time.Second) })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dfs := newFakeCluster(t)
			restarted := dfs.master(testReplicaIP)
			withData := dfs.replica(testReplica2IP, testGoneIP, false, 40)
			env := newTakeoverEnv(t, testGoneIP, []string{testReplicaIP, testReplica2IP})
			markPromoted(env.replicas[0], env.master.Name, 10*time.Second)
			require.NoError(t, env.c.Update(t.Context(), env.replicas[0]))
			tc.restart(env, restarted)

			_, err := env.reconcile(t)
			require.NoError(t, err)

			assert.Contains(t, withData.list(), "slaveof no one")
			assert.Contains(t, restarted.list(), "slaveof "+testReplica2IP+" 9999")
			assert.Equal(t, resources.Master, env.pod(t, env.replicas[1]).Labels[resources.RoleLabelKey])
		})
	}
}

// The replica that took over cannot be probed for a moment. It may already be master,
// so the operator must retry instead of reading the error as "not promoted" and
// electing the stale replica.
func TestPodLifecyclePromotedReplicaProbeErrorBlocksElection(t *testing.T) {
	dfs := newFakeCluster(t)
	newMaster := dfs.master(testReplicaIP)
	stale := dfs.replica(testReplica2IP, testGoneIP, false, 40)
	env := newTakeoverEnv(t, testGoneIP, []string{testReplicaIP, testReplica2IP})
	markPromoted(env.replicas[0], env.master.Name, 5*time.Second)
	require.NoError(t, env.c.Update(t.Context(), env.replicas[0]))
	newMaster.reply("info replication", "-ERR injected probe failure\r\n")

	result, err := env.reconcile(t)
	assert.True(t, err != nil || result.RequeueAfter > 0, "the election must be retried")
	assert.NotContains(t, stale.list(), "slaveof no one", "a probe error must not elect the stale replica")
	assert.NotContains(t, strings.Join(stale.list(), "\n"), "slaveof", "nothing is reconfigured while the probe fails")

	newMaster.set(func(d *fakeDragonfly) { delete(d.replies, "info replication") })
	_, err = env.reconcile(t)
	require.NoError(t, err)
	assert.NotContains(t, stale.list(), "slaveof no one")
	assert.Contains(t, stale.list(), "slaveof "+testReplicaIP+" 9999")
	assert.Equal(t, resources.Master, env.pod(t, env.replicas[0]).Labels[resources.RoleLabelKey])
}

// markPromoted gives pod the promotion mark the operator writes before a promotion,
// marked ago before now, for its current container.
func markPromoted(pod *corev1.Pod, from string, ago time.Duration) {
	pod.Annotations[resources.PromotingFromAnnotationKey] = from
	pod.Annotations[resources.PromotingContainerAnnotationKey] = pod.Status.ContainerStatuses[0].ContainerID
	pod.Annotations[resources.PromotingSinceAnnotationKey] = time.Now().Add(-ago).UTC().Format(time.RFC3339Nano)
}

func count(list []string, item string) int {
	n := 0
	for _, s := range list {
		if s == item {
			n++
		}
	}
	return n
}

// The chosen replica starts terminating while the operator still checks it, for
// example because the rolling update or an eviction deleted it. The operator must
// not hand the master role to it; the retry takes over to the other replica.
func TestPodLifecycleSkipsCandidateThatStartsTerminating(t *testing.T) {
	dfs := newFakeCluster(t)
	dfs.master(testMasterIP)
	replica := dfs.replica(testReplicaIP, testMasterIP, true, 42)
	replica2 := dfs.replica(testReplica2IP, testMasterIP, true, 40)
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP, testReplica2IP})
	candidate := env.replicas[0]
	candidate.Finalizers = []string{"test.dragonflydb.io/hold"}
	require.NoError(t, env.c.Update(t.Context(), candidate))
	var deleted atomic.Bool
	replica.set(func(d *fakeDragonfly) {
		d.onCommand = func(command string) {
			if command == "ping" && deleted.CompareAndSwap(false, true) {
				assert.NoError(t, env.c.Delete(t.Context(), candidate.DeepCopy()))
			}
		}
	})

	result, err := env.reconcile(t)
	require.NoError(t, err)
	require.True(t, deleted.Load())
	assert.NotZero(t, result.RequeueAfter)
	assert.NotContains(t, replica.list(), "repltakeover 5", "a terminating replica must not take over")

	_, err = env.reconcile(t)
	require.NoError(t, err)
	assert.Contains(t, replica2.list(), "repltakeover 5")
	assert.NotContains(t, replica2.list(), "slaveof no one")
	assert.Equal(t, resources.Master, env.pod(t, env.replicas[1]).Labels[resources.RoleLabelKey])
}

// Failover and rolling update change the topology of one instance one at a time: a
// failover waits while the rolling update holds the instance's topology lock.
func TestPodLifecycleWaitsForTopologyLock(t *testing.T) {
	dfs := newFakeCluster(t)
	dfs.master(testMasterIP)
	replica := dfs.replica(testReplicaIP, testMasterIP, true, 42)
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP})

	unlock := lockTopology(env.df)
	done := make(chan error)
	go func() {
		_, err := env.reconcile(t)
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	assert.NotContains(t, replica.list(), "repltakeover 5", "no takeover while another topology change runs")
	unlock()
	require.NoError(t, <-done)
	assert.Contains(t, replica.list(), "repltakeover 5")
}

// The rolling update ran REPLTAKEOVER and has not relabelled the pods yet: the pod
// labeled master already answers as replica. An ordinary lifecycle reconcile must wait
// for the rolling update's topology lock instead of "repairing" that state by
// promoting the old master back.
func TestPodLifecycleReplicaReconcileWaitsForTopologyLock(t *testing.T) {
	dfs := newFakeCluster(t)
	oldMaster := dfs.replica(testMasterIP, testReplicaIP, true, 42)
	dfs.master(testReplicaIP)
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP}, notTerminating())

	unlock := lockTopology(env.df)
	done := make(chan error)
	go func() {
		_, err := env.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(env.replicas[0])})
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	assert.NotContains(t, oldMaster.list(), "slaveof no one", "no replication change while the rolling update holds the lock")

	// The rolling update finishes its handover, then releases the lock.
	newMaster := env.pod(t, env.replicas[0])
	newMaster.Labels[resources.RoleLabelKey] = resources.Master
	newMaster.Annotations[resources.MasterIpAnnotationKey] = testReplicaIP
	require.NoError(t, env.c.Update(t.Context(), newMaster))
	old := env.pod(t, env.master)
	old.Labels[resources.RoleLabelKey] = resources.Replica
	old.Annotations = map[string]string{resources.MasterIpAnnotationKey: testReplicaIP}
	require.NoError(t, env.c.Update(t.Context(), old))
	unlock()

	require.NoError(t, <-done)
	assert.NotContains(t, oldMaster.list(), "slaveof no one", "the old master must not be promoted back")
	assert.Equal(t, resources.Master, env.pod(t, env.replicas[0]).Labels[resources.RoleLabelKey])
}

// After a node loss the terminating master no longer answers, so nothing can be
// handed over and the operator promotes the replica as before.
func TestPodLifecyclePromotesWhenTerminatingMasterIsGone(t *testing.T) {
	dfs := newFakeCluster(t)
	replica := dfs.replica(testReplicaIP, testGoneIP, false, 42)
	env := newTakeoverEnv(t, testGoneIP, []string{testReplicaIP})

	_, err := env.reconcile(t)
	require.NoError(t, err)

	commands := strings.Join(replica.list(), "\n")
	assert.Contains(t, commands, "slaveof no one")
	assert.NotContains(t, commands, "repltakeover")
	assert.Equal(t, resources.Master, env.pod(t, env.replicas[0]).Labels[resources.RoleLabelKey])
}

// A master behind a blackhole accepts the connection but never replies. The role
// probe must give up after terminatingMasterProbeTimeout, not after the client's
// 10 s read timeout, so a lost master delays the promotion by at most the probe.
func TestPodLifecycleProbeTimeoutHonouredForBlackholedMaster(t *testing.T) {
	dfs := newFakeCluster(t)
	master := dfs.master(testMasterIP)
	master.set(func(d *fakeDragonfly) { d.blackhole = true })
	replica := dfs.replica(testReplicaIP, testMasterIP, false, 42)
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP})

	start := time.Now()
	_, err := env.reconcile(t)
	elapsed := time.Since(start)
	require.NoError(t, err)

	assert.Less(t, elapsed, 2*terminatingMasterProbeTimeout+time.Second, "the probe must honour its context deadline")
	assert.Contains(t, replica.list(), "slaveof no one")
}

// The replica's metadata still names the terminating master, but the replica itself
// streams from another node. REPLTAKEOVER would hand over from the wrong master, so
// the operator must check the live replication source and not take over.
func TestPodLifecycleTakeoverRequiresLiveReplicationSource(t *testing.T) {
	dfs := newFakeCluster(t)
	dfs.master(testMasterIP)
	replica := dfs.replica(testReplicaIP, testReplica2IP, true, 42)
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP})
	require.Equal(t, testMasterIP, env.replicas[0].Annotations[resources.MasterIpAnnotationKey])

	_, err := env.reconcile(t)
	require.NoError(t, err)

	assert.NotContains(t, replica.list(), "repltakeover 5", "the replica does not follow the terminating master")
}

// When no replica can take over, for example because its replication link broke, the
// operator promotes one with SLAVE OF NO ONE. The terminating master would keep
// acknowledging writes on its open connections until SIGTERM, so it is shut down
// first, and nothing it acknowledges after the promotion can be lost.
func TestPodLifecycleFencesLiveMasterBeforePromotion(t *testing.T) {
	dfs := newFakeCluster(t)
	master := dfs.master(testMasterIP)
	replica := dfs.replica(testReplicaIP, testMasterIP, false, 42)
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP})

	_, err := env.reconcile(t)
	require.NoError(t, err)

	assert.NotContains(t, strings.Join(replica.list(), "\n"), "repltakeover")
	shutdownAt, promoteAt := master.seq("shutdown"), replica.seq("slaveof no one")
	require.NotZero(t, shutdownAt, "the live master must be shut down")
	require.NotZero(t, promoteAt, "the replica must be promoted")
	assert.Less(t, shutdownAt, promoteAt, "the old master must stop acknowledging writes before the replica becomes master")
	assert.Equal(t, resources.Master, env.pod(t, env.replicas[0]).Labels[resources.RoleLabelKey])
}

// A failed REPLTAKEOVER leaves the old master serving as master, so it is fenced
// before the fallback promotion too.
func TestPodLifecycleFencesLiveMasterAfterFailedTakeover(t *testing.T) {
	dfs := newFakeCluster(t)
	master := dfs.master(testMasterIP)
	replica := dfs.replica(testReplicaIP, testMasterIP, true, 42)
	replica.reply("repltakeover 5", "-ERR Couldn't execute takeover\r\n")
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP})

	_, err := env.reconcile(t)
	require.NoError(t, err)

	require.NotZero(t, replica.seq("repltakeover 5"))
	shutdownAt, promoteAt := master.seq("shutdown"), replica.seq("slaveof no one")
	require.NotZero(t, shutdownAt)
	require.NotZero(t, promoteAt)
	assert.Less(t, shutdownAt, promoteAt)
}

// Promoting while the old master still serves recreates the window in which it acks
// writes the new master never sees. While the preStop window runs, a fence that did
// not stop the old master is retried, and the old master keeps its label so the retry
// still knows which pod to fence.
func TestPodLifecycleRetriesFenceUntilMasterStops(t *testing.T) {
	dfs := newFakeCluster(t)
	master := dfs.master(testMasterIP)
	master.set(func(d *fakeDragonfly) { d.ignoreShutdown = true })
	replica := dfs.replica(testReplicaIP, testMasterIP, false, 42)
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP})

	result, err := env.reconcile(t)
	require.NoError(t, err)
	assert.NotZero(t, result.RequeueAfter, "the fence must be retried")
	assert.NotZero(t, master.seq("shutdown"))
	assert.NotContains(t, replica.list(), "slaveof no one", "no promotion while the old master still serves")
	assert.Equal(t, resources.Master, env.pod(t, env.master).Labels[resources.RoleLabelKey], "the fencing target must keep its label")

	master.set(func(d *fakeDragonfly) { d.ignoreShutdown = false })
	_, err = env.reconcile(t)
	require.NoError(t, err)
	assert.Contains(t, replica.list(), "slaveof no one")
	assert.Equal(t, resources.Master, env.pod(t, env.replicas[0]).Labels[resources.RoleLabelKey])
	assert.NotContains(t, env.pod(t, env.master).Labels, resources.RoleLabelKey, "the old master loses its label once the replica is promoted")
}

// The preStop window is over, but that does not prove kubelet's SIGTERM reached the old
// master: as long as it answers as master, the operator keeps fencing and does not
// promote. It promotes once the old master stops.
func TestPodLifecycleKeepsFencingAfterPreStopWindow(t *testing.T) {
	dfs := newFakeCluster(t)
	master := dfs.master(testMasterIP)
	master.set(func(d *fakeDragonfly) { d.ignoreShutdown = true })
	replica := dfs.replica(testReplicaIP, testMasterIP, false, 42)
	// Deleted 15 s ago: the 10 s preStop window is over.
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP}, deletedAgo(15*time.Second))

	for range 2 {
		result, err := env.reconcile(t)
		require.NoError(t, err)
		assert.NotZero(t, result.RequeueAfter, "the fence must be retried")
	}
	assert.NotContains(t, replica.list(), "slaveof no one", "no promotion while the old master answers as master")
	assert.GreaterOrEqual(t, count(master.list(), "shutdown"), 2)

	master.stop()
	_, err := env.reconcile(t)
	require.NoError(t, err)
	assert.Contains(t, replica.list(), "slaveof no one")
}

// Without a replica that can be promoted, the terminating master stays up: it holds
// the only copy of the data until kubelet stops it.
func TestPodLifecycleKeepsLiveMasterWithoutCandidate(t *testing.T) {
	dfs := newFakeCluster(t)
	master := dfs.master(testMasterIP)
	dfs.replica(testReplicaIP, testMasterIP, false, 42)
	env := newTakeoverEnv(t, testMasterIP, []string{testReplicaIP})
	replica := env.replicas[0]
	replica.Status.Conditions = []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionFalse}}
	replica.Status.ContainerStatuses[0].Ready = false
	require.NoError(t, env.c.Status().Update(t.Context(), replica))

	_, err := env.reconcile(t)
	require.NoError(t, err)

	assert.NotContains(t, master.list(), "shutdown")
}

// takeoverEnv is a Dragonfly with a drained, terminating master pod and its
// replica pods in a fake API server.
type takeoverEnv struct {
	c        client.Client
	r        *DfPodLifeCycleReconciler
	df       *dfv1alpha1.Dragonfly
	master   *corev1.Pod
	replicas []*corev1.Pod
}

type envConfig struct {
	deletedAgo     time.Duration
	notTerminating bool
	funcs          []interceptor.Funcs
}

type envOption func(*envConfig)

// deletedAgo sets when the old master's pod was deleted.
func deletedAgo(d time.Duration) envOption { return func(c *envConfig) { c.deletedAgo = d } }

// notTerminating leaves the master's pod running instead of terminating.
func notTerminating() envOption { return func(c *envConfig) { c.notTerminating = true } }

// intercept routes the fake API client's calls through funcs.
func intercept(funcs interceptor.Funcs) envOption {
	return func(c *envConfig) { c.funcs = append(c.funcs, funcs) }
}

func newTakeoverEnv(t *testing.T, masterIP string, replicaIPs []string, opts ...envOption) *takeoverEnv {
	t.Helper()
	var cfg envConfig
	for _, opt := range opts {
		opt(&cfg)
	}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, dfv1alpha1.AddToScheme(scheme))
	df := &dfv1alpha1.Dragonfly{
		ObjectMeta: metav1.ObjectMeta{Name: "df", Namespace: "default"},
		Spec:       dfv1alpha1.DragonflySpec{Replicas: int32(1 + len(replicaIPs))},
		Status:     dfv1alpha1.DragonflyStatus{Phase: PhaseReady},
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
				Annotations: map[string]string{},
			},
			Status: corev1.PodStatus{
				Phase:             corev1.PodRunning,
				PodIP:             ip,
				Conditions:        []corev1.PodCondition{{Type: corev1.ContainersReady, Status: corev1.ConditionTrue}},
				ContainerStatuses: []corev1.ContainerStatus{{Name: resources.DragonflyContainerName, Ready: true, ContainerID: "containerd://" + name}},
			},
		}
	}
	env := &takeoverEnv{df: df, master: newPod("df-0", masterIP, resources.Master)}
	// An eviction sets the deletion timestamp, the end of the grace period, while the
	// container still runs its preStop hook.
	if !cfg.notTerminating {
		env.master.DeletionGracePeriodSeconds = ptr.To(int64(testGracePeriodSeconds))
		env.master.DeletionTimestamp = ptr.To(metav1.NewTime(time.Now().Add(testGracePeriodSeconds*time.Second - cfg.deletedAgo)))
		env.master.Finalizers = []string{"test.dragonflydb.io/hold"}
	}
	objs := []client.Object{df, env.master}
	for i, ip := range replicaIPs {
		replica := newPod(fmt.Sprintf("df-%d", i+1), ip, resources.Replica)
		replica.Annotations[resources.MasterIpAnnotationKey] = masterIP
		env.replicas = append(env.replicas, replica)
		objs = append(objs, replica)
	}

	builder := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(df)
	for _, f := range cfg.funcs {
		builder = builder.WithInterceptorFuncs(f)
	}
	env.c = builder.Build()
	env.r = &DfPodLifeCycleReconciler{Reconciler: Reconciler{Client: env.c, Scheme: scheme, EventRecorder: record.NewFakeRecorder(100)}}
	return env
}

// reconcile runs the pod lifecycle reconciler for the old master's pod event.
func (e *takeoverEnv) reconcile(t *testing.T) (ctrl.Result, error) {
	t.Helper()
	return e.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(e.master)})
}

// pod returns the current state of pod in the API server.
func (e *takeoverEnv) pod(t *testing.T, pod *corev1.Pod) *corev1.Pod {
	t.Helper()
	var current corev1.Pod
	require.NoError(t, e.c.Get(t.Context(), client.ObjectKeyFromObject(pod), &current))
	return &current
}

// commandSeq orders commands across all fake servers of a test.
var commandSeq atomic.Int64

type commandLog struct {
	mu       sync.Mutex
	commands []string
	seqs     []int64
}

func (l *commandLog) add(command string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.commands = append(l.commands, command)
	l.seqs = append(l.seqs, commandSeq.Add(1))
}

// seq returns the global sequence number of the first matching command, or 0.
func (l *commandLog) seq(command string) int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, c := range l.commands {
		if c == command {
			return l.seqs[i]
		}
	}
	return 0
}

func (l *commandLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.commands...)
}

// fakeCluster holds the fake Dragonfly servers of one test by IP, so REPLTAKEOVER on
// a replica can shut its master down.
type fakeCluster struct {
	t     *testing.T
	mu    sync.Mutex
	nodes map[string]*fakeDragonfly
}

func newFakeCluster(t *testing.T) *fakeCluster {
	return &fakeCluster{t: t, nodes: map[string]*fakeDragonfly{}}
}

func (fc *fakeCluster) node(ip string) *fakeDragonfly {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.nodes[ip]
}

func (fc *fakeCluster) master(ip string) *fakeDragonfly {
	return fc.serve(ip, &fakeDragonfly{role: "master"})
}

func (fc *fakeCluster) replica(ip, masterIP string, linkUp bool, offset int) *fakeDragonfly {
	return fc.serve(ip, &fakeDragonfly{role: "slave", masterHost: masterIP, linkUp: linkUp, offset: offset})
}

// fakeDragonfly answers the operator's commands on the admin port of one IP like a
// Dragonfly node: SLAVE OF, REPLTAKEOVER and SHUTDOWN change its state, and it
// records every command it receives.
type fakeDragonfly struct {
	commandLog

	mu         sync.Mutex
	role       string // "master" or "slave"
	masterHost string
	linkUp     bool
	offset     int
	// startedAt is when the node's Dragonfly process started (INFO server uptime).
	startedAt time.Time
	replies   map[string]string
	// ignoreShutdown makes SHUTDOWN reply OK while the node keeps serving.
	ignoreShutdown bool
	// blackhole accepts connections but never replies, like a partitioned node.
	blackhole bool
	// onCommand runs before the node answers a command.
	onCommand func(command string)
	ln        net.Listener
	conns     map[net.Conn]struct{}
	down      bool
}

func (fc *fakeCluster) serve(ip string, d *fakeDragonfly) *fakeDragonfly {
	t := fc.t
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(resources.DragonflyAdminPort)))
	require.NoError(t, err)
	d.ln, d.conns, d.replies = ln, map[net.Conn]struct{}{}, map[string]string{}
	if d.startedAt.IsZero() {
		d.startedAt = time.Now().Add(-time.Hour)
	}
	fc.mu.Lock()
	fc.nodes[ip] = d
	fc.mu.Unlock()

	var wg sync.WaitGroup
	t.Cleanup(func() {
		d.stop()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			d.mu.Lock()
			if d.down {
				d.mu.Unlock()
				conn.Close()
				return
			}
			d.conns[conn] = struct{}{}
			d.mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				d.handle(t, fc, ip, conn)
			}()
		}
	}()
	return d
}

// reply overrides the reply to a command.
func (d *fakeDragonfly) reply(command, response string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.replies[command] = response
}

func (d *fakeDragonfly) set(f func(d *fakeDragonfly)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	f(d)
}

// stop closes the listener and every connection, like a Dragonfly that exits.
func (d *fakeDragonfly) stop() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.down = true
	d.ln.Close()
	for conn := range d.conns {
		conn.Close()
	}
}

func (d *fakeDragonfly) replicationInfo() string {
	if d.role == "master" {
		return "role:master\r\nconnected_slaves:0\r\n"
	}
	link := "down"
	if d.linkUp {
		link = "up"
	}
	return fmt.Sprintf("role:slave\r\nmaster_host:%s\r\nmaster_port:%d\r\nmaster_link_status:%s\r\nmaster_last_io_seconds_ago:0\r\nmaster_sync_in_progress:0\r\nslave_repl_offset:%d\r\n",
		d.masterHost, resources.DragonflyAdminPort, link, d.offset)
}

func (d *fakeDragonfly) handle(t *testing.T, fc *fakeCluster, ip string, conn net.Conn) {
	defer conn.Close()
	bulk := func(s string) string { return fmt.Sprintf("$%d\r\n%s\r\n", len(s), s) }
	reader := bufio.NewReader(conn)
	for {
		args, err := readRESPArray(reader)
		if err != nil {
			return
		}
		command := strings.ToLower(strings.Join(args, " "))
		d.add(command)
		d.mu.Lock()
		hook, blackhole := d.onCommand, d.blackhole
		d.mu.Unlock()
		if blackhole {
			continue
		}
		if hook != nil {
			hook(command)
		}

		d.mu.Lock()
		response, overridden := d.replies[command]
		stopAfterReply := false
		switch {
		case overridden:
		case strings.HasPrefix(command, "hello "):
			response = "-ERR unknown command\r\n"
		case strings.HasPrefix(command, "client "), strings.HasPrefix(command, "config set "):
			response = "+OK\r\n"
		case command == "ping":
			response = "+PONG\r\n"
		case command == "info persistence":
			response = bulk("loading:0\r\n")
		case command == "info server":
			response = bulk(fmt.Sprintf("uptime_in_seconds:%d\r\n", int(time.Since(d.startedAt).Seconds())))
		case command == "info replication":
			response = bulk(d.replicationInfo())
		case command == "slaveof no one":
			d.role, d.masterHost = "master", ""
			response = "+OK\r\n"
		case strings.HasPrefix(command, "slaveof "):
			d.role, d.masterHost = "slave", args[1]
			d.linkUp = fc.node(args[1]) != nil
			response = "+OK\r\n"
		case strings.HasPrefix(command, "repltakeover "):
			if d.role == "slave" && d.linkUp {
				if old := fc.node(d.masterHost); old != nil {
					old.stop()
				}
				d.role, d.masterHost = "master", ""
				response = "+OK\r\n"
			} else {
				response = "-ERR Couldn't execute takeover\r\n"
			}
		case command == "shutdown":
			response = "+OK\r\n"
			stopAfterReply = !d.ignoreShutdown
		default:
			t.Errorf("unexpected command to %s: %v", ip, args)
			response = "-ERR unexpected command\r\n"
		}
		d.mu.Unlock()
		if _, err := io.WriteString(conn, response); err != nil {
			return
		}
		if stopAfterReply {
			d.stop()
			return
		}
	}
}
