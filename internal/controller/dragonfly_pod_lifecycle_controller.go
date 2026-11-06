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
	"time"

	"github.com/dragonflydb/dragonfly-operator/internal/resources"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

type DfPodLifeCycleReconciler struct {
	Reconciler
}

// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// This reconcile events focuses on configuring the given pods either as a `master`
// or `replica` as they go through their lifecycle. This also focus on the failing
// over to replica's part to make sure one `master` is always available.
func (r *DfPodLifeCycleReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	log.Info("received", "pod", req.NamespacedName)
	var pod corev1.Pod
	err := r.Client.Get(ctx, req.NamespacedName, &pod)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(fmt.Errorf("failed to get pod: %w", err))
	}

	dfName, err := getDragonflyName(&pod)
	if err != nil {
		log.Error(err, "failed to get Dragonfly name from pod labels")
		return ctrl.Result{}, nil
	}

	dfi, err := r.getDragonflyInstance(ctx, types.NamespacedName{
		Name:      dfName,
		Namespace: pod.Namespace,
	}, log)
	if err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(fmt.Errorf("failed to get dragonfly instance: %w", err))
	}
	defer dfi.Close()

	podReady, readinessErr := dfi.isPodReady(ctx, &pod)
	if readinessErr != nil {
		return ctrl.Result{}, fmt.Errorf("failed to verify pod readiness: %w", readinessErr)
	}

	master, err := dfi.getMaster(ctx)
	if err != nil {
		if isMasterError(err) {
			log.Info("failed to get master pod", "error", err)

			var takeoverTarget *corev1.Pod
			if errors.Is(err, ErrNoHealthyMaster) {
				// A replica that already took over in the master's preStop hook is
				// adopted as is: the election would otherwise prefer a lagging replica.
				var hookErr error
				takeoverTarget, hookErr = dfi.preStopTakeoverTarget(ctx)
				if hookErr != nil {
					return ctrl.Result{}, fmt.Errorf("failed to look up preStop takeover target: %w", hookErr)
				}

				if takeoverTarget == nil {
					// The master may still be running its preStop REPLTAKEOVER hook.
					// Promoting a replica now would detach it before the final writes are synced.
					inFlight, hookErr := dfi.preStopTakeoverInFlight(ctx)
					if hookErr != nil {
						return ctrl.Result{}, fmt.Errorf("failed to check preStop takeover: %w", hookErr)
					}
					if inFlight {
						log.Info("master is terminating, waiting for its preStop takeover before promoting")
						return ctrl.Result{RequeueAfter: time.Second}, nil
					}
				}
			}

			if errors.Is(err, ErrIncorrectMasters) || errors.Is(err, ErrNoHealthyMaster) {
				if err = dfi.deleteMasterRoleLabel(ctx); err != nil {
					return ctrl.Result{}, fmt.Errorf("failed to delete master role label: %w", err)
				}
			}

			allPods, err := dfi.getPods(ctx)
			if err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to list dragonfly pods: %w", err)
			}

			masterCandidate := takeoverTarget
			if masterCandidate == nil {
				masterCandidate = selectMasterCandidate(allPods.Items, func(p *corev1.Pod) bool {
					ready, err := dfi.isPodReady(ctx, p)
					if err != nil {
						log.Error(err, "failed to check readiness for candidate", "pod", p.Name)
						return false
					}
					return ready
				}, func(p *corev1.Pod) MasterCandidate {
					return dfi.getMasterCandidate(ctx, p)
				})
			}
			if masterCandidate == nil {
				log.Info("no healthy pod available to set up a master")
				if dfiStatus := dfi.getStatus(); dfiStatus.Phase == PhaseReady || dfiStatus.Phase == PhaseReadyOld {
					dfiStatus.Phase = PhaseNotReady
					if err = dfi.patchStatus(ctx, dfiStatus); err != nil {
						return ctrl.Result{}, fmt.Errorf("failed to update the dragonfly status: %w", err)
					}
				}
				// Always requeue when no master candidate is available to avoid
				// stalling master election on transient readiness errors.
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
			master = masterCandidate

			if err = dfi.configureReplication(ctx, master); err != nil {
				// Check for transient replication errors.
				if isReplicationCancelledError(err) {
					log.Info("replication cancelled during initial setup (transient), will retry", "error", err)
					return ctrl.Result{RequeueAfter: 3 * time.Second}, nil
				}
				return ctrl.Result{}, fmt.Errorf("failed to configure replication: %w", err)
			}
			// Replication was just configured. Return and let the next reconciliation
			// work with fresh pod data (the pod now has updated labels).
			r.EventRecorder.Event(dfi.df, corev1.EventTypeNormal, "Replication", "Initial replication configured")

			// Ensure we still poll the current pod if it triggered this event and isn't ready
			if !podReady {
				log.Info("pod not ready yet, will retry after initial replication config", "pod", pod.Name)
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}

			return ctrl.Result{}, nil
		} else {
			return ctrl.Result{}, fmt.Errorf("failed to get master pod: %w", err)
		}
	}

	masterRole, masterRoleErr := dfi.getRedisRole(ctx, master)
	if masterRoleErr != nil {
		log.Info("failed to verify master status in redis", "error", masterRoleErr)
	} else if masterRole != resources.Master {
		log.Info("Pod labeled as master is running as replica. Promoting it.", "pod", master.Name)
		if err := dfi.replicaOfNoOne(ctx, master); err != nil {
			return ctrl.Result{}, fmt.Errorf("failed to promote master: %w", err)
		}
		return ctrl.Result{RequeueAfter: 2 * time.Second}, nil
	}

	if !podReady {
		log.Info("pod not ready yet, will retry", "pod", pod.Name)
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	if roleExists(&pod) {
		status := dfi.getStatus()
		recovering := status.Phase == PhaseConfiguring
		if recovering && masterRoleErr != nil {
			return ctrl.Result{}, fmt.Errorf("failed to verify master role while recovering replication: %w", masterRoleErr)
		}
		if recovering || status.Phase == PhaseReady || status.Phase == PhaseReadyOld {
			// is something wrong? check if all replicas have a matching role and revamp accordingly
			log.Info("non-deletion event for a pod with an existing role. checking if something is wrong", "pod", pod.Name, "role", pod.Labels[resources.RoleLabelKey])

			if err = dfi.checkAndConfigureReplicas(ctx, master.Status.PodIP); err != nil {
				// Check for transient replication errors
				if isReplicationCancelledError(err) {
					log.Info("replication cancelled (transient), will retry", "error", err)
					return ctrl.Result{RequeueAfter: 3 * time.Second}, nil
				}
				return ctrl.Result{}, fmt.Errorf("failed to check and configure replicas: %w", err)
			}

			message := "Checked and configured replication"
			if recovering {
				// Master promotion may have succeeded before the Ready patch failed.
				status.Phase = PhaseReady
				if err = dfi.patchStatus(ctx, status); err != nil {
					return ctrl.Result{}, fmt.Errorf("failed to update the dragonfly status: %w", err)
				}
				message = "Recovered from interrupted replication configuration"
				log.Info(message, "master", master.Name)
			}
			r.EventRecorder.Event(dfi.df, corev1.EventTypeNormal, "Replication", message)
		}
	} else {
		log.Info("pod does not have a role label", "pod", pod.Name)

		if err = dfi.configureReplica(ctx, &pod, master.Status.PodIP); err != nil {
			// Check for transient replication errors
			if isReplicationCancelledError(err) {
				log.Info("replication cancelled (transient), will retry", "error", err)
				return ctrl.Result{RequeueAfter: 3 * time.Second}, nil
			}
			return ctrl.Result{}, fmt.Errorf("failed to configure pod as replica: %w", err)
		}

		r.EventRecorder.Event(dfi.df, corev1.EventTypeNormal, "Replication", "Configured a new replica")
	}

	if dfi.df.Spec.EnableReplicationReadinessGate {
		if isMaster(&pod) {
			if err := dfi.patchReplicationReadyCondition(ctx, &pod, true); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to patch replication ready condition: %w", err)
			}
		} else if isReplica(&pod) {
			stable, stableErr := dfi.isReplicaStable(ctx, &pod)
			if stableErr != nil {
				stable = false
			}
			if err := dfi.patchReplicationReadyCondition(ctx, &pod, stable); err != nil {
				return ctrl.Result{}, fmt.Errorf("failed to patch replication ready condition: %w", err)
			}
			if !stable {
				return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
			}
		}
	}

	return ctrl.Result{}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *DfPodLifeCycleReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		WithEventFilter(
			predicate.Funcs{
				UpdateFunc: func(e event.UpdateEvent) bool {
					return e.ObjectNew.GetLabels()[resources.KubernetesAppNameLabelKey] == resources.KubernetesAppName
				},
				CreateFunc: func(e event.CreateEvent) bool {
					return e.Object.GetLabels()[resources.KubernetesAppNameLabelKey] == resources.KubernetesAppName
				},
				DeleteFunc: func(e event.DeleteEvent) bool {
					return e.Object.GetLabels()[resources.KubernetesAppNameLabelKey] == resources.KubernetesAppName
				},
			}).
		Named("DragonflyPodLifecycle").
		For(&corev1.Pod{}).
		Complete(r)
}
