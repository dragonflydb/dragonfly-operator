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
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"

	dfv1alpha1 "github.com/dragonflydb/dragonfly-operator/api/v1alpha1"
	"github.com/dragonflydb/dragonfly-operator/internal/resources"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestPodLifecycleRecoversConfiguringPhase(t *testing.T) {
	const masterIP, replicaIP = "127.0.0.1", "::1"
	serveReplicationInfo(t, masterIP, "role:master\r\n")
	replicaChecks := serveReplicationInfo(t, replicaIP, "role:slave\r\nmaster_host:"+masterIP+"\r\nmaster_link_status:up\r\n")

	ctx := t.Context()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, dfv1alpha1.AddToScheme(scheme))
	df := &dfv1alpha1.Dragonfly{
		ObjectMeta: metav1.ObjectMeta{Name: "df", Namespace: "default"},
		Spec:       dfv1alpha1.DragonflySpec{Replicas: 2},
		Status:     dfv1alpha1.DragonflyStatus{Phase: PhaseConfiguring},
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
	master := newPod("df-0", masterIP, resources.Master)
	replica := newPod("df-1", replicaIP, resources.Replica)
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(df, master, replica).WithStatusSubresource(df).Build()
	recorder := record.NewFakeRecorder(10)
	r := &DfPodLifeCycleReconciler{Reconciler: Reconciler{Client: c, Scheme: scheme, EventRecorder: recorder}}

	result, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(replica)})
	require.NoError(t, err)
	assert.True(t, result.IsZero())
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(df), df))
	assert.Equal(t, PhaseReady, df.Status.Phase)
	assert.Len(t, replicaChecks, 1, "replication should be checked before marking the instance Ready")
	assert.Contains(t, drainEvents(recorder), "Normal Replication Recovered from interrupted replication configuration")

	var currentMaster corev1.Pod
	require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(master), &currentMaster))
	assert.Equal(t, master.Labels, currentMaster.Labels)
}

// The reconciler dials each pod on the fixed admin port. The IPv4 and IPv6
// loopback addresses let both endpoints use that port without a cluster.
func serveReplicationInfo(t *testing.T, ip, replicationInfo string) <-chan struct{} {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(resources.DragonflyAdminPort)))
	require.NoError(t, err)
	done := make(chan struct{})
	checked := make(chan struct{}, 1)
	t.Cleanup(func() {
		ln.Close()
		<-done
	})

	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		for {
			args, err := readRESPArray(reader)
			if err != nil {
				return
			}
			var response string
			command := strings.ToLower(strings.Join(args, " "))
			switch {
			case strings.HasPrefix(command, "hello "):
				response = "-ERR unknown command\r\n"
			case strings.HasPrefix(command, "client "):
				response = "+OK\r\n"
			case command == "info persistence":
				response = "$11\r\nloading:0\r\n\r\n"
			case command == "info replication":
				select {
				case checked <- struct{}{}:
				default:
				}
				response = fmt.Sprintf("$%d\r\n%s\r\n", len(replicationInfo), replicationInfo)
			default:
				t.Errorf("unexpected command to %s: %v", ip, args)
				response = "-ERR unexpected command\r\n"
			}
			if _, err := io.WriteString(conn, response); err != nil {
				return
			}
		}
	}()
	return checked
}
