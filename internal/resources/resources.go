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

package resources

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	resourcesv1 "github.com/dragonflydb/dragonfly-operator/api/v1alpha1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var (
	dflyUserGroup int64 = 999
)

// operatorManagedLabels are set and owned by the operator. User-supplied labels
// that collide with any of these keys are rejected to prevent misconfiguration
// (e.g. breaking the StatefulSet selector or misrepresenting ownership).
var operatorManagedLabels = map[string]bool{
	KubernetesAppComponentLabelKey: true,
	KubernetesAppInstanceLabelKey:  true,
	KubernetesAppNameLabelKey:      true,
	KubernetesAppVersionLabelKey:   true,
	KubernetesPartOfLabelKey:       true,
	KubernetesManagedByLabelKey:    true,
	DragonflyNameLabelKey:          true,
}

func checkLabels(field string, labels map[string]string) error {
	for key := range labels {
		if operatorManagedLabels[key] {
			return fmt.Errorf("%s: cannot override operator-managed label %q", field, key)
		}
	}
	return nil
}

func hasCustomProbes(df *resourcesv1.Dragonfly) bool {
	return (df.Spec.CustomLivenessProbeConfigMap != nil && df.Spec.CustomLivenessProbeConfigMap.Name != "") ||
		(df.Spec.CustomReadinessProbeConfigMap != nil && df.Spec.CustomReadinessProbeConfigMap.Name != "") ||
		(df.Spec.CustomStartupProbeConfigMap != nil && df.Spec.CustomStartupProbeConfigMap.Name != "")
}

// returns the custom ConfigMap name if set, or "<dfName>-<suffix>" otherwise
func probeConfigMapName(dfName, suffix string, custom *corev1.LocalObjectReference) string {
	if custom != nil && custom.Name != "" {
		return custom.Name
	}
	return fmt.Sprintf("%s-%s", dfName, suffix)
}

// append probe ConfigMap volumes and mounts into the StatefulSet
func appendProbeVolumesAndMounts(sts *appsv1.StatefulSet, livenessCM, readinessCM, startupCM string) {
	probes := []struct {
		volumeName    string
		configMapName string
		scriptKey     string
	}{
		{LivenessProbeVolumeName, livenessCM, LivenessScriptKey},
		{ReadinessProbeVolumeName, readinessCM, ReadinessScriptKey},
		{StartupProbeVolumeName, startupCM, StartupScriptKey},
	}
	for _, p := range probes {
		sts.Spec.Template.Spec.Volumes = append(sts.Spec.Template.Spec.Volumes,
			corev1.Volume{
				Name: p.volumeName,
				VolumeSource: corev1.VolumeSource{
					ConfigMap: &corev1.ConfigMapVolumeSource{
						LocalObjectReference: corev1.LocalObjectReference{Name: p.configMapName},
					},
				},
			},
		)
		sts.Spec.Template.Spec.Containers[0].VolumeMounts = append(
			sts.Spec.Template.Spec.Containers[0].VolumeMounts,
			corev1.VolumeMount{
				Name:      p.volumeName,
				MountPath: ProbeMountPath + "/" + p.scriptKey,
				SubPath:   p.scriptKey,
			},
		)
	}
}

// generateProbeConfigMap builds a ConfigMap owned by the Dragonfly instance for a single probe script.
func generateProbeConfigMap(df *resourcesv1.Dragonfly, name, key, script string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: df.Namespace,
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: df.APIVersion,
					Kind:       df.Kind,
					Name:       df.Name,
					UID:        df.UID,
				},
			},
			Labels:      generateResourceLabels(df),
			Annotations: generateResourceAnnotations(df),
		},
		Data: map[string]string{
			key: script,
		},
	}
}

// GenerateDragonflyResources returns the resources required for a Dragonfly
// Instance
func GenerateDragonflyResources(df *resourcesv1.Dragonfly, defaultDragonflyImage string) ([]client.Object, error) {
	if err := checkLabels("spec.labels", df.Spec.Labels); err != nil {
		return nil, err
	}
	if df.Spec.PodMetadata != nil {
		if err := checkLabels("spec.podMetadata.labels", df.Spec.PodMetadata.Labels); err != nil {
			return nil, err
		}
	}
	if df.Spec.OwnedObjectsMetadata != nil {
		if err := checkLabels("spec.ownedObjectsMetadata.labels", df.Spec.OwnedObjectsMetadata.Labels); err != nil {
			return nil, err
		}
	}
	if df.Spec.ServiceSpec != nil {
		if err := checkLabels("spec.serviceSpec.labels", df.Spec.ServiceSpec.Labels); err != nil {
			return nil, err
		}
	}

	var resources []client.Object

	image := df.Spec.Image
	if image == "" {
		if defaultDragonflyImage != "" {
			image = defaultDragonflyImage
		} else {
			image = fmt.Sprintf("%s:%s", DragonflyImage, Version)
		}
	}

	// Create a StatefulSet, Headless Service
	statefulset := appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      df.Name,
			Namespace: df.Namespace,
			// Useful for automatically deleting the resources when the Dragonfly object is deleted
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: df.APIVersion,
					Kind:       df.Kind,
					Name:       df.Name,
					UID:        df.UID,
				},
			},
			Labels:      generateResourceLabels(df),
			Annotations: generateResourceAnnotations(df),
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas:    &df.Spec.Replicas,
			ServiceName: df.Name,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					DragonflyNameLabelKey:     df.Name,
					KubernetesPartOfLabelKey:  KubernetesPartOf,
					KubernetesAppNameLabelKey: KubernetesAppName,
				},
			},
			UpdateStrategy: appsv1.StatefulSetUpdateStrategy{
				Type: appsv1.OnDeleteStatefulSetStrategyType,
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						DragonflyNameLabelKey:     df.Name,
						KubernetesPartOfLabelKey:  KubernetesPartOf,
						KubernetesAppNameLabelKey: KubernetesAppName,
					},
					Annotations: map[string]string{},
				},
				Spec: corev1.PodSpec{
					ImagePullSecrets: df.Spec.ImagePullSecrets,
					// The kubelet projects a variable for every Service in the namespace,
					// and Dragonfly reads DFLY_-prefixed variables as flags and exits on
					// one it does not recognize. A Service named dfly-* therefore stops
					// every Dragonfly pod in the namespace from starting, whatever the
					// instance is called. Nothing the kubelet injects can parse as a flag,
					// so none of these variables are useful here.
					EnableServiceLinks:            ptr.To(false),
					TerminationGracePeriodSeconds: ptr.To(int64(DefaultTerminationGracePeriodSeconds)),
					Containers: []corev1.Container{
						{
							Name:  DragonflyContainerName,
							Image: image,
							Ports: []corev1.ContainerPort{
								{
									Name:          DragonflyPortName,
									ContainerPort: DragonflyPort,
								},
								{
									Name:          DragonflyAdminPortName,
									ContainerPort: DragonflyAdminPort,
								},
							},
							Args: DefaultDragonflyArgs,
							Env: append(df.Spec.Env, corev1.EnvVar{
								// Use the admin port for health checks — it never requires TLS,
								// making probes work correctly on TLS-enabled clusters.
								Name:  "HEALTHCHECK_PORT",
								Value: fmt.Sprintf("%d", DragonflyAdminPort),
							}),
							// Default probes use the image-embedded healthcheck script.
							// When custom probe ConfigMaps are set, these are replaced below.
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									Exec: &corev1.ExecAction{
										Command: []string{
											"/bin/sh",
											"/usr/local/bin/healthcheck.sh",
										},
									},
								},
								FailureThreshold:    3,
								InitialDelaySeconds: 10,
								PeriodSeconds:       10,
								SuccessThreshold:    1,
								TimeoutSeconds:      5,
							},
							LivenessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									Exec: &corev1.ExecAction{
										Command: []string{
											"/bin/sh",
											"/usr/local/bin/healthcheck.sh",
										},
									},
								},
								FailureThreshold:    3,
								InitialDelaySeconds: 10,
								PeriodSeconds:       10,
								SuccessThreshold:    1,
								TimeoutSeconds:      5,
							},
							// An exec sleep rather than the sleep action: it dies with the
							// container, so a master that REPLTAKEOVER shut down terminates
							// at once instead of waiting out the delay. It needs a `sleep`
							// binary in the image: the official Dragonfly images have one, a
							// distroless image does not, and the hook then fails and the pod
							// stops at once, without the takeover window. Every deletion that
							// does not shut Dragonfly down first, a replica during a rolling
							// update or scale-down included, waits up to PreStopDelaySeconds.
							Lifecycle: &corev1.Lifecycle{
								PreStop: &corev1.LifecycleHandler{
									Exec: &corev1.ExecAction{
										Command: []string{"sleep", fmt.Sprintf("%d", PreStopDelaySeconds)},
									},
								},
							},
							ImagePullPolicy: df.Spec.ImagePullPolicy,
						},
					},
				},
			},
		},
	}

	if df.Spec.EnableReplicationReadinessGate {
		statefulset.Spec.Template.Spec.ReadinessGates = []corev1.PodReadinessGate{
			{ConditionType: corev1.PodConditionType(ReplicationReadyConditionType)},
		}
	}

	if df.Spec.PodManagementPolicy != "" {
		statefulset.Spec.PodManagementPolicy = appsv1.PodManagementPolicyType(df.Spec.PodManagementPolicy)
	}

	if len(df.Spec.InitContainers) > 0 {
		statefulset.Spec.Template.Spec.InitContainers = df.Spec.InitContainers
	}

	// Skip Assigning FileSystem Group. Required for platforms such as Openshift that require IDs to not be set, as it injects a fixed randomized ID per namespace into all pods.
	// Skip Assigning FileSystem Group if podSecurityContext is set as well.
	if !df.Spec.SkipFSGroup && df.Spec.PodSecurityContext == nil {
		statefulset.Spec.Template.Spec.SecurityContext = &corev1.PodSecurityContext{
			FSGroup: &dflyUserGroup,
		}
	}

	// set podSecurityContext if one is specified
	if df.Spec.PodSecurityContext != nil {
		statefulset.Spec.Template.Spec.SecurityContext = df.Spec.PodSecurityContext
	}

	// set terminationGracePeriodSeconds if one is specified
	if df.Spec.TerminationGracePeriodSeconds != nil {
		statefulset.Spec.Template.Spec.TerminationGracePeriodSeconds = df.Spec.TerminationGracePeriodSeconds
	}

	// set containerSecurityContext if one is specified
	if df.Spec.ContainerSecurityContext != nil {
		statefulset.Spec.Template.Spec.Containers[0].SecurityContext = df.Spec.ContainerSecurityContext
	}

	// set only if resources are specified
	if df.Spec.Resources != nil {
		statefulset.Spec.Template.Spec.Containers[0].Resources = *df.Spec.Resources
	}

	if df.Spec.Args != nil {
		statefulset.Spec.Template.Spec.Containers[0].Args = append(statefulset.Spec.Template.Spec.Containers[0].Args, df.Spec.Args...)
	}
	if df.Spec.MemcachedPort != 0 {
		statefulset.Spec.Template.Spec.Containers[0].Args = append(statefulset.Spec.Template.Spec.Containers[0].Args, fmt.Sprintf("%s=%d", MemcachedPortArg, df.Spec.MemcachedPort))
		statefulset.Spec.Template.Spec.Containers[0].Ports = append(statefulset.Spec.Template.Spec.Containers[0].Ports, corev1.ContainerPort{
			Name:          MemcachedPortName,
			ContainerPort: df.Spec.MemcachedPort,
		})
	}

	if df.Spec.AclFromSecret != nil {
		statefulset.Spec.Template.Spec.Volumes = append(statefulset.Spec.Template.Spec.Volumes, corev1.Volume{
			Name: AclVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: df.Spec.AclFromSecret.Name,
					Items: []corev1.KeyToPath{
						{
							Key:  df.Spec.AclFromSecret.Key,
							Path: AclFileName,
						},
					},
				},
			},
		})

		statefulset.Spec.Template.Spec.Containers[0].VolumeMounts = append(statefulset.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      AclVolumeName,
			MountPath: AclDir,
		})

		statefulset.Spec.Template.Spec.Containers[0].Args = append(statefulset.Spec.Template.Spec.Containers[0].Args, fmt.Sprintf("%s=%s/%s", AclFileArg, AclDir, AclFileName))
	}

	// Doc: https://www.dragonflydb.io/blog/a-preview-of-dragonfly-ssd-tiering
	if df.Spec.Tiering != nil {

		tieringVolumeName := "tiering"
		tieringMountName := "/dragonfly/tiering"
		tieringDirName := "vol"

		if df.Spec.Tiering.PersistentVolumeClaimSpec != nil {
			statefulset.Spec.VolumeClaimTemplates = append(statefulset.Spec.VolumeClaimTemplates, corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:        tieringVolumeName,
					Labels:      generateResourceLabels(df),
					Annotations: generateResourceAnnotations(df),
				},
				Spec: *df.Spec.Tiering.PersistentVolumeClaimSpec,
			})

			statefulset.Spec.Template.Spec.Containers[0].VolumeMounts = append(
				statefulset.Spec.Template.Spec.Containers[0].VolumeMounts,
				corev1.VolumeMount{
					Name:      tieringVolumeName,
					MountPath: tieringMountName,
				},
			)
		}

		statefulset.Spec.Template.Spec.Containers[0].Args = append(statefulset.Spec.Template.Spec.Containers[0].Args, fmt.Sprintf("--tiered_prefix=%s/%s", tieringMountName, tieringDirName))
	}

	if df.Spec.Snapshot != nil {
		// validate mutual exclusivity of PVC spec and existing PVC name
		if df.Spec.Snapshot.PersistentVolumeClaimSpec != nil && df.Spec.Snapshot.ExistingPersistentVolumeClaimName != "" {
			return nil, fmt.Errorf("persistentVolumeClaimSpec and existingPersistentVolumeClaimName are mutually exclusive")
		}

		// err if pvc is not specified & s3 sir is not present while cron is specified
		if df.Spec.Snapshot.Cron != "" && df.Spec.Snapshot.PersistentVolumeClaimSpec == nil && df.Spec.Snapshot.ExistingPersistentVolumeClaimName == "" && df.Spec.Snapshot.Dir == "" {
			return nil, fmt.Errorf("cron specified without a persistent volume claim")
		}

		snapshotDir := df.Spec.Snapshot.Dir
		if df.Spec.Snapshot.Dir == "" {
			snapshotDir = SnapshotsDir
		}

		if df.Spec.Snapshot.PersistentVolumeClaimSpec != nil {
			// attach and use the PVC if specified
			statefulset.Spec.VolumeClaimTemplates = append(statefulset.Spec.VolumeClaimTemplates, corev1.PersistentVolumeClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name: SnapshotsVolumeName,
					Labels: map[string]string{
						DragonflyNameLabelKey:     df.Name,
						KubernetesPartOfLabelKey:  KubernetesPartOf,
						KubernetesAppNameLabelKey: KubernetesAppName,
					},
				},
				Spec: *df.Spec.Snapshot.PersistentVolumeClaimSpec,
			})

			statefulset.Spec.Template.Spec.Containers[0].VolumeMounts = append(statefulset.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name:      SnapshotsVolumeName,
				MountPath: snapshotDir,
			})
		}

		if df.Spec.Snapshot.ExistingPersistentVolumeClaimName != "" {
			// use an existing PVC
			statefulset.Spec.Template.Spec.Volumes = append(statefulset.Spec.Template.Spec.Volumes, corev1.Volume{
				Name: SnapshotsVolumeName,
				VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
						ClaimName: df.Spec.Snapshot.ExistingPersistentVolumeClaimName,
					},
				},
			})

			statefulset.Spec.Template.Spec.Containers[0].VolumeMounts = append(statefulset.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name:      SnapshotsVolumeName,
				MountPath: snapshotDir,
			})
		}

		statefulset.Spec.Template.Spec.Containers[0].Args = append(statefulset.Spec.Template.Spec.Containers[0].Args, fmt.Sprintf("%s=%s", SnapshotsDirArg, snapshotDir))

		if df.Spec.Snapshot.Cron != "" {
			statefulset.Spec.Template.Spec.Containers[0].Args = append(statefulset.Spec.Template.Spec.Containers[0].Args, fmt.Sprintf("%s=%s", SnapshotsCronArg, df.Spec.Snapshot.Cron))
		}
	}

	if df.Spec.TLSSecretRef != nil {
		statefulset.Spec.Template.Spec.Volumes = append(statefulset.Spec.Template.Spec.Volumes, corev1.Volume{
			Name: TLSVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: df.Spec.TLSSecretRef.Name,
				},
			},
		})

		statefulset.Spec.Template.Spec.Containers[0].VolumeMounts = append(statefulset.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
			Name:      TLSVolumeName,
			ReadOnly:  true,
			MountPath: TLSDir,
		})

		statefulset.Spec.Template.Spec.Containers[0].Args = append(statefulset.Spec.Template.Spec.Containers[0].Args, []string{
			// no TLS on admin port by default
			NoTLSOnAdminPortArg,
			TLSArg,
			fmt.Sprintf("%s=%s/%s", TLSCertPathArg, TLSDir, TLSCertFileName),
			fmt.Sprintf("%s=%s/%s", TLSKeyPathArg, TLSDir, TLSKeyFileName),
		}...)
	}

	// Pod labels/annotations: apply deprecated fields first, then podMetadata wins.
	// Operator-managed keys are rejected at the top of this function so merging is safe.
	if df.Spec.Annotations != nil {
		maps.Copy(statefulset.Spec.Template.ObjectMeta.Annotations, df.Spec.Annotations)
	}
	if df.Spec.Labels != nil {
		maps.Copy(statefulset.Spec.Template.ObjectMeta.Labels, df.Spec.Labels)
	}
	if df.Spec.PodMetadata != nil {
		maps.Copy(statefulset.Spec.Template.ObjectMeta.Labels, df.Spec.PodMetadata.Labels)
		maps.Copy(statefulset.Spec.Template.ObjectMeta.Annotations, df.Spec.PodMetadata.Annotations)
	}

	if df.Spec.Affinity != nil {
		statefulset.Spec.Template.Spec.Affinity = df.Spec.Affinity
	}

	if df.Spec.NodeSelector != nil {
		statefulset.Spec.Template.Spec.NodeSelector = df.Spec.NodeSelector
	}

	if df.Spec.Tolerations != nil {
		statefulset.Spec.Template.Spec.Tolerations = df.Spec.Tolerations
	}

	if df.Spec.TopologySpreadConstraints != nil {
		statefulset.Spec.Template.Spec.TopologySpreadConstraints = df.Spec.TopologySpreadConstraints
	}

	if df.Spec.ServiceAccountName != "" {
		statefulset.Spec.Template.Spec.ServiceAccountName = df.Spec.ServiceAccountName
	}

	if df.Spec.PriorityClassName != "" {
		statefulset.Spec.Template.Spec.PriorityClassName = df.Spec.PriorityClassName
	}

	if df.Spec.Authentication != nil {
		if df.Spec.Authentication.PasswordFromSecret != nil {
			// load the secret key as a password into env
			statefulset.Spec.Template.Spec.Containers[0].Env = append(statefulset.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{
				Name: "DFLY_requirepass",
				ValueFrom: &corev1.EnvVarSource{
					SecretKeyRef: df.Spec.Authentication.PasswordFromSecret,
				},
			})
		}

		if df.Spec.Authentication.ClientCaCertSecret != nil {
			// mount the secrets as a volume
			statefulset.Spec.Template.Spec.Volumes = append(statefulset.Spec.Template.Spec.Volumes, corev1.Volume{
				Name: TLSCACertVolumeName,
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: df.Spec.Authentication.ClientCaCertSecret.Name,
						Items: []corev1.KeyToPath{
							{
								Key:  df.Spec.Authentication.ClientCaCertSecret.Key,
								Path: TLSCACertFileName,
							},
						},
					},
				},
			})

			// mount it
			statefulset.Spec.Template.Spec.Containers[0].VolumeMounts = append(statefulset.Spec.Template.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name:      TLSCACertVolumeName,
				MountPath: TLSCACertDir,
			})

			// pass it as an arg
			statefulset.Spec.Template.Spec.Containers[0].Args = append(statefulset.Spec.Template.Spec.Containers[0].Args, fmt.Sprintf("%s=%s/%s", TLSCACertPathArg, TLSCACertDir, TLSCACertFileName))
		}

		if df.Spec.Authentication.LDAP != nil {
			if df.Spec.MemcachedPort == AuthSidecarPort {
				return nil, fmt.Errorf("spec.memcachedPort cannot be %d when LDAP authentication is enabled", AuthSidecarPort)
			}
			statefulset.Spec.Template.Spec.Containers[0].Args = append(statefulset.Spec.Template.Spec.Containers[0].Args,
				fmt.Sprintf("%s=true", AuthValidateArg),
				fmt.Sprintf("%s=http://127.0.0.1:%d/validate", AuthValidateURLArg, AuthSidecarPort),
			)
			authSidecar, err := generateAuthSidecarContainer(df.Spec.Authentication.LDAP)
			if err != nil {
				return nil, err
			}
			statefulset.Spec.Template.Spec.Containers = append(statefulset.Spec.Template.Spec.Containers, authSidecar)
		}
	}

	// When custom probe ConfigMaps are set, switch probes to use mounted scripts
	// and wire volumes/mounts. Otherwise keep the default image-embedded healthcheck
	// to avoid triggering a rolling update on operator upgrade.
	if hasCustomProbes(df) {
		c := &statefulset.Spec.Template.Spec.Containers[0]
		c.ReadinessProbe.Exec.Command = []string{"/bin/sh", ProbeMountPath + "/" + ReadinessScriptKey}
		c.LivenessProbe.Exec.Command = []string{"/bin/sh", ProbeMountPath + "/" + LivenessScriptKey}
		c.StartupProbe = &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{
				Exec: &corev1.ExecAction{
					Command: []string{"/bin/sh", ProbeMountPath + "/" + StartupScriptKey},
				},
			},
			FailureThreshold:    60,
			InitialDelaySeconds: 0,
			PeriodSeconds:       5,
			SuccessThreshold:    1,
			TimeoutSeconds:      5,
		}

		livenessConfigMapName := probeConfigMapName(df.Name, LivenessProbeConfigMapSuffix, df.Spec.CustomLivenessProbeConfigMap)
		readinessConfigMapName := probeConfigMapName(df.Name, ReadinessProbeConfigMapSuffix, df.Spec.CustomReadinessProbeConfigMap)
		startupConfigMapName := probeConfigMapName(df.Name, StartupProbeConfigMapSuffix, df.Spec.CustomStartupProbeConfigMap)

		appendProbeVolumesAndMounts(&statefulset,
			livenessConfigMapName, readinessConfigMapName, startupConfigMapName,
		)

		// Generate default ConfigMaps for probes not overridden by the user.
		if df.Spec.CustomLivenessProbeConfigMap == nil || df.Spec.CustomLivenessProbeConfigMap.Name == "" {
			resources = append(resources, generateProbeConfigMap(df, livenessConfigMapName, LivenessScriptKey, defaultLivenessScript))
		}
		if df.Spec.CustomReadinessProbeConfigMap == nil || df.Spec.CustomReadinessProbeConfigMap.Name == "" {
			resources = append(resources, generateProbeConfigMap(df, readinessConfigMapName, ReadinessScriptKey, defaultReadinessScript))
		}
		if df.Spec.CustomStartupProbeConfigMap == nil || df.Spec.CustomStartupProbeConfigMap.Name == "" {
			resources = append(resources, generateProbeConfigMap(df, startupConfigMapName, StartupScriptKey, defaultStartupScript))
		}
	}

	// Mount extra volume mounts into the main container before additionalContainers
	// are merged in: that merge prepends additional containers and would shift the
	// main container off index 0.
	statefulset.Spec.Template.Spec.Containers[0].VolumeMounts = mergeNamedSlices(
		statefulset.Spec.Template.Spec.Containers[0].VolumeMounts, df.Spec.AdditionalVolumeMounts,
		func(m corev1.VolumeMount) string { return m.Name })

	statefulset.Spec.Template.Spec.Containers = mergeNamedSlices(
		statefulset.Spec.Template.Spec.Containers, df.Spec.AdditionalContainers,
		func(c corev1.Container) string { return c.Name })

	statefulset.Spec.Template.Spec.Volumes = mergeNamedSlices(
		statefulset.Spec.Template.Spec.Volumes, df.Spec.AdditionalVolumes,
		func(v corev1.Volume) string { return v.Name })

	if df.Spec.PersistentVolumeClaimRetentionPolicy != nil {
		statefulset.Spec.PersistentVolumeClaimRetentionPolicy = df.Spec.PersistentVolumeClaimRetentionPolicy
	}

	resources = append(resources, &statefulset)

	serviceName := df.Name
	if df.Spec.ServiceSpec != nil && df.Spec.ServiceSpec.Name != "" {
		serviceName = df.Spec.ServiceSpec.Name
	}

	service := corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      serviceName,
			Namespace: df.Namespace,
			// Useful for automatically deleting the resources when the Dragonfly object is deleted
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: df.APIVersion,
					Kind:       df.Kind,
					Name:       df.Name,
					UID:        df.UID,
				},
			},
			Labels:      generateResourceLabels(df),
			Annotations: generateResourceAnnotations(df),
		},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{
				DragonflyNameLabelKey:     df.Name,
				KubernetesAppNameLabelKey: KubernetesAppName,
				RoleLabelKey:              Master,
			},
			Ports: []corev1.ServicePort{
				{
					Name: DragonflyPortName,
					Port: DragonflyPort,
				},
			},
		},
	}

	if df.Spec.ServiceSpec != nil {
		service.Spec.Type = df.Spec.ServiceSpec.Type
		maps.Copy(service.Annotations, df.Spec.ServiceSpec.Annotations)
		maps.Copy(service.Labels, df.Spec.ServiceSpec.Labels)
		service.Spec.Ports[0].NodePort = df.Spec.ServiceSpec.NodePort
	}
	if df.Spec.MemcachedPort != 0 {
		service.Spec.Ports = append(service.Spec.Ports, corev1.ServicePort{
			Name: MemcachedPortName,
			Port: df.Spec.MemcachedPort,
		})
	}

	resources = append(resources, &service)

	pdb := policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:      df.Name,
			Namespace: df.Namespace,
			// Useful for automatically deleting the resources when the Dragonfly object is deleted
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: df.APIVersion,
					Kind:       df.Kind,
					Name:       df.Name,
					UID:        df.UID,
				},
			},
			Labels:      generateResourceLabels(df),
			Annotations: generateResourceAnnotations(df),
		},
		Spec: policyv1.PodDisruptionBudgetSpec{
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					DragonflyNameLabelKey:     df.Name,
					KubernetesPartOfLabelKey:  KubernetesPartOf,
					KubernetesAppNameLabelKey: KubernetesAppName,
				},
			},
		},
	}

	// Apply custom PDB configuration
	if df.Spec.Pdb == nil || (df.Spec.Pdb.MaxUnavailable == nil && df.Spec.Pdb.MinAvailable == nil) {
		pdb.Spec.MaxUnavailable = &intstr.IntOrString{
			Type:   intstr.Int,
			IntVal: 1,
		}
	} else if df.Spec.Pdb.MaxUnavailable != nil {
		pdb.Spec.MaxUnavailable = df.Spec.Pdb.MaxUnavailable
	} else if df.Spec.Pdb.MinAvailable != nil {
		pdb.Spec.MinAvailable = df.Spec.Pdb.MinAvailable
	}

	if df.Spec.Replicas > 1 && df.Spec.Pdb.PdbEnabled() {
		resources = append(resources, &pdb)
	}

	return resources, nil
}

func generateAuthSidecarContainer(ldap *resourcesv1.LDAPAuthentication) (corev1.Container, error) {
	// Unset optional settings are left out so the sidecar applies its defaults.
	env := []corev1.EnvVar{
		{Name: "HTTP_PORT", Value: fmt.Sprintf("%d", AuthSidecarPort)},
	}
	if ldap.HTTP != nil {
		if ldap.HTTP.ReadHeaderTimeout != nil {
			env = append(env, corev1.EnvVar{Name: "HTTP_READ_HEADER_TIMEOUT", Value: ldap.HTTP.ReadHeaderTimeout.Duration.String()})
		}
		if ldap.HTTP.ReadTimeout != nil {
			env = append(env, corev1.EnvVar{Name: "HTTP_READ_TIMEOUT", Value: ldap.HTTP.ReadTimeout.Duration.String()})
		}
		if ldap.HTTP.WriteTimeout != nil {
			env = append(env, corev1.EnvVar{Name: "HTTP_WRITE_TIMEOUT", Value: ldap.HTTP.WriteTimeout.Duration.String()})
		}
		if ldap.HTTP.IdleTimeout != nil {
			env = append(env, corev1.EnvVar{Name: "HTTP_IDLE_TIMEOUT", Value: ldap.HTTP.IdleTimeout.Duration.String()})
		}
		if ldap.HTTP.ShutdownTimeout != nil {
			env = append(env, corev1.EnvVar{Name: "HTTP_SHUTDOWN_TIMEOUT", Value: ldap.HTTP.ShutdownTimeout.Duration.String()})
		}
	}

	env = append(env, corev1.EnvVar{Name: "LDAP_SERVERS", Value: strings.Join(ldap.Servers, ",")})
	if ldap.TimeoutConnection != nil {
		env = append(env, corev1.EnvVar{Name: "LDAP_TIMEOUT_CONNECTION", Value: ldap.TimeoutConnection.Duration.String()})
	}
	if ldap.TimeoutLDAPOperation != nil {
		env = append(env, corev1.EnvVar{Name: "LDAP_TIMEOUT_LDAP_OPERATION", Value: ldap.TimeoutLDAPOperation.Duration.String()})
	}

	if ldap.UseStartTLS {
		env = append(env, corev1.EnvVar{Name: "LDAP_USE_STARTTLS", Value: "true"})
	}
	if ldap.TLSCACertSecret != nil {
		env = append(env, corev1.EnvVar{
			Name:      "LDAP_TLS_CA_CERT",
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: ldap.TLSCACertSecret},
		})
	}
	if ldap.TLSCertSecret != nil {
		env = append(env, corev1.EnvVar{
			Name:      "LDAP_TLS_CERT",
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: ldap.TLSCertSecret},
		})
	}
	if ldap.TLSKeySecret != nil {
		env = append(env, corev1.EnvVar{
			Name:      "LDAP_TLS_KEY",
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: ldap.TLSKeySecret},
		})
	}

	env = append(env,
		corev1.EnvVar{Name: "LDAP_SEARCH_BIND_DN", Value: ldap.SearchBindDN},
		corev1.EnvVar{
			Name: "LDAP_SEARCH_BIND_PASSWORD",
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &ldap.SearchBindPasswordFromSecret,
			},
		},
		corev1.EnvVar{Name: "LDAP_USER_SEARCH_BASE_DN", Value: ldap.UserSearchBaseDN},
	)
	if ldap.UserSearchFilter != "" {
		env = append(env, corev1.EnvVar{Name: "LDAP_USER_SEARCH_FILTER", Value: ldap.UserSearchFilter})
	}
	if ldap.UserSearchAttribute != "" {
		env = append(env, corev1.EnvVar{Name: "LDAP_USER_SEARCH_ATTRIBUTE", Value: ldap.UserSearchAttribute})
	}
	if ldap.UserSearchDNAttribute != "" {
		env = append(env, corev1.EnvVar{Name: "LDAP_USER_SEARCH_DN_ATTRIBUTE", Value: ldap.UserSearchDNAttribute})
	}
	if ldap.UserSearchScope != "" {
		env = append(env, corev1.EnvVar{Name: "LDAP_USER_SEARCH_SCOPE", Value: ldap.UserSearchScope})
	}

	if len(ldap.GroupMappings) > 0 {
		// The sidecar reads the mappings as a JSON array.
		type groupMapping struct {
			GroupDN string `json:"group_dn"`
			ACLUser string `json:"acl_user"`
		}
		mappings := make([]groupMapping, 0, len(ldap.GroupMappings))
		for _, mapping := range ldap.GroupMappings {
			mappings = append(mappings, groupMapping{GroupDN: mapping.GroupDN, ACLUser: mapping.ACLUser})
		}
		raw, err := json.Marshal(mappings)
		if err != nil {
			return corev1.Container{}, fmt.Errorf("failed to encode LDAP group mappings: %w", err)
		}
		env = append(env, corev1.EnvVar{Name: "LDAP_GROUP_MAPPINGS", Value: string(raw)})
	}
	if ldap.GroupSearchBaseDN != "" {
		env = append(env, corev1.EnvVar{Name: "LDAP_GROUP_SEARCH_BASE_DN", Value: ldap.GroupSearchBaseDN})
	}
	if ldap.GroupSearchFilter != "" {
		env = append(env, corev1.EnvVar{Name: "LDAP_GROUP_SEARCH_FILTER", Value: ldap.GroupSearchFilter})
	}
	if ldap.GroupSearchAttribute != "" {
		env = append(env, corev1.EnvVar{Name: "LDAP_GROUP_SEARCH_ATTRIBUTE", Value: ldap.GroupSearchAttribute})
	}
	if ldap.GroupSearchDNAttribute != "" {
		env = append(env, corev1.EnvVar{Name: "LDAP_GROUP_SEARCH_DN_ATTRIBUTE", Value: ldap.GroupSearchDNAttribute})
	}
	if ldap.GroupSearchScope != "" {
		env = append(env, corev1.EnvVar{Name: "LDAP_GROUP_SEARCH_SCOPE", Value: ldap.GroupSearchScope})
	}

	probe := func() *corev1.Probe {
		return &corev1.Probe{
			HTTPGet: &corev1.HTTPGetAction{
				Path: "/healthz",
				Port: intstr.FromInt32(AuthSidecarPort),
			},
			FailureThreshold: 3,
			PeriodSeconds:    10,
			SuccessThreshold: 1,
			TimeoutSeconds:   5,
		}
	}

	image := ldap.Image
	if image == "" {
		image = fmt.Sprintf("%s:%s", AuthSidecarImage, AuthSidecarVersion)
	}

	container := corev1.Container{
		Name:           AuthSidecarContainerName,
		Image:          image,
		Env:            env,
		ReadinessProbe: probe(),
		LivenessProbe:  probe(),
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: new(false),
			ReadOnlyRootFilesystem:   new(true),
			RunAsNonRoot:             new(true),
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"},
			},
		},
	}
	if ldap.Resources != nil {
		container.Resources = *ldap.Resources
	}
	return container, nil
}

// mergeNamedSlices will merge base into override, override takes precendence
func mergeNamedSlices[T any](base, override []T, getName func(T) string) []T {
	existing := make(map[string]bool, len(override))
	for _, item := range override {
		existing[getName(item)] = true
	}

	result := make([]T, len(override))
	copy(result, override)

	for _, item := range base {
		if !existing[getName(item)] {
			result = append(result, item)
		}
	}

	return result
}

func generateResourceLabels(df *resourcesv1.Dragonfly) map[string]string {
	labels := map[string]string{
		KubernetesAppComponentLabelKey: KubernetesAppComponent,
		KubernetesAppInstanceLabelKey:  df.Name,
		KubernetesAppNameLabelKey:      KubernetesAppName,
		KubernetesAppVersionLabelKey:   Version,
		KubernetesPartOfLabelKey:       KubernetesPartOf,
		KubernetesManagedByLabelKey:    DragonflyOperatorName,
		DragonflyNameLabelKey:          df.Name,
	}

	if df.Spec.OwnedObjectsMetadata != nil {
		maps.Copy(labels, df.Spec.OwnedObjectsMetadata.Labels)
	}

	return labels
}

func generateResourceAnnotations(df *resourcesv1.Dragonfly) map[string]string {
	annotations := map[string]string{}
	if df.Spec.OwnedObjectsMetadata != nil {
		maps.Copy(annotations, df.Spec.OwnedObjectsMetadata.Annotations)
	}

	return annotations
}
