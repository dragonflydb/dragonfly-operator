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

package v1alpha1

import (
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// EDIT THIS FILE!  THIS IS SCAFFOLDING FOR YOU TO OWN!
// NOTE: json tags are required.  Any new fields you add must have json tags for the fields to be serialized.

// DragonflySpec defines the desired state of Dragonfly.
// An empty podManagementPolicy is treated as OrderedReady, so updates to an
// existing instance are still accepted when the field was left unset.
// +kubebuilder:validation:XValidation:rule="(has(self.podManagementPolicy) && size(self.podManagementPolicy) > 0 ? self.podManagementPolicy : 'OrderedReady') == (has(oldSelf.podManagementPolicy) && size(oldSelf.podManagementPolicy) > 0 ? oldSelf.podManagementPolicy : 'OrderedReady')",message="podManagementPolicy is immutable; delete and recreate the Dragonfly instance to change it"
type DragonflySpec struct {
	// INSERT ADDITIONAL SPEC FIELDS - desired state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// Replicas is the total number of Dragonfly instances including the master
	Replicas int32 `json:"replicas,omitempty"`

	// (Optional) podManagementPolicy of the Dragonfly StatefulSet.
	// OrderedReady (default) starts and stops pods one at a time, in order.
	// Parallel starts and stops pods at the same time, so a pod that cannot
	// schedule does not block the rest of the instance from starting.
	// This field is immutable. The API server rejects a change, and the
	// operator leaves the existing StatefulSet policy in place. Delete and
	// recreate the Dragonfly instance to change it.
	// +optional
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Enum=OrderedReady;Parallel
	PodManagementPolicy string `json:"podManagementPolicy,omitempty"`

	// Image is the Dragonfly image to use
	Image string `json:"image,omitempty"`

	// (Optional) imagePullPolicy to set to Dragonfly, default is Always
	// +optional
	// +kubebuilder:validation:Optional
	// +kubebuilder:default:="Always"
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// (Optional) imagePullSecrets to set to Dragonfly
	// +optional
	// +kubebuilder:validation:Optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// (Optional) Dragonfly container args to pass to the container
	// Refer to the Dragonfly documentation for the list of supported args
	// +optional
	// +kubebuilder:validation:Optional
	Args []string `json:"args,omitempty"`

	// (Optional) Acl file Secret to pass to the container
	// +optional
	// +kubebuilder:validation:Optional
	AclFromSecret *corev1.SecretKeySelector `json:"aclFromSecret,omitempty"`

	// Deprecated: use spec.podMetadata.annotations instead.
	// +optional
	// +kubebuilder:validation:Optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// Deprecated: use spec.podMetadata.labels instead.
	// +optional
	// +kubebuilder:validation:Optional
	Labels map[string]string `json:"labels,omitempty"`

	// (Optional) Labels and annotations to add to the Dragonfly pods.
	// +optional
	// +kubebuilder:validation:Optional
	PodMetadata *MetadataSpec `json:"podMetadata,omitempty"`

	// (Optional) Env variables to add to the Dragonfly pods.
	// +optional
	// +kubebuilder:validation:Optional
	Env []corev1.EnvVar `json:"env,omitempty"`

	// (Optional) Additional containers to add to dragonflycluster. Replace container on name collision.
	// +optional
	// +kubebuilder:validation:Optional
	AdditionalContainers []corev1.Container `json:"additionalContainers,omitempty"`

	// (Optional) Additional volumes to add to dragonflycluster. Replace volume on name collision.
	// +optional
	// +kubebuilder:validation:Optional
	AdditionalVolumes []corev1.Volume `json:"additionalVolumes,omitempty"`

	// (Optional) Additional volume mounts to add to the Dragonfly main container.
	// Pair with additionalVolumes to mount an extra volume — e.g. back the snapshot
	// dir with an emptyDir. Replace mount on name collision.
	// +optional
	// +kubebuilder:validation:Optional
	AdditionalVolumeMounts []corev1.VolumeMount `json:"additionalVolumeMounts,omitempty"`

	// (Optional) PersistentVolumeClaimRetentionPolicy for StatefulSet PVCs.
	// Controls whether PVCs are deleted when the StatefulSet is deleted or scaled down.
	// +optional
	// +kubebuilder:validation:Optional
	PersistentVolumeClaimRetentionPolicy *appsv1.StatefulSetPersistentVolumeClaimRetentionPolicy `json:"persistentVolumeClaimRetentionPolicy,omitempty"`

	// (Optional) Dragonfly container resource limits. Any container limits
	// can be specified.
	// +optional
	// +kubebuilder:validation:Optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// (Optional) Dragonfly pod affinity
	// +optional
	// +kubebuilder:validation:Optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// (Optional) Dragonfly pod node selector
	// +optional
	// +kubebuilder:validation:Optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// (Optional) Dragonfly memcached port
	// +optional
	// +kubebuilder:validation:Optional
	MemcachedPort int32 `json:"memcachedPort,omitempty"`

	// (Optional) Dragonfly pod tolerations
	// +optional
	// +kubebuilder:validation:Optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// (Optional) Dragonfly pod topologySpreadConstraints
	// +optional
	// +kubebuilder:validation:Optional
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`

	// (Optional) Dragonfly Authentication mechanism
	// +optional
	// +kubebuilder:validation:Optional
	Authentication *Authentication `json:"authentication,omitempty"`

	// (Optional) Dragonfly container security context
	// +optional
	// +kubebuilder:validation:Optional
	ContainerSecurityContext *corev1.SecurityContext `json:"containerSecurityContext,omitempty"`

	// (Optional) Dragonfly pod security context
	// +optional
	// +kubebuilder:validation:Optional
	PodSecurityContext *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`

	// (Optional) Duration in seconds the Dragonfly pod needs to terminate gracefully.
	// Raise it when the shutdown snapshot of a large dataset needs more than the
	// Kubernetes default of 30 seconds. Defaults to the Kubernetes default when unset.
	// +optional
	// +kubebuilder:validation:Optional
	// +kubebuilder:validation:Minimum=0
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`

	// (Optional) Dragonfly pod service account name
	// +optional
	// +kubebuilder:validation:Optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// (Optional) Dragonfly pod priority class name
	// +optional
	// +kubebuilder:validation:Optional
	PriorityClassName string `json:"priorityClassName,omitempty"`

	// (Optional) Dragonfly TLS secret to used for TLS
	// Connections to Dragonfly. Dragonfly instance  must
	// have access to this secret and be in the same namespace
	// +optional
	// +kubebuilder:validation:Optional
	TLSSecretRef *corev1.SecretReference `json:"tlsSecretRef,omitempty"`

	// (Optional) Dragonfly SSD Tiering configuration
	// +optional
	// +kubebuilder:validation:Optional
	Tiering *Tiering `json:"tiering,omitempty"`

	// (Optional) Dragonfly Snapshot configuration
	// +optional
	// +kubebuilder:validation:Optional
	Snapshot *Snapshot `json:"snapshot,omitempty"`

	// (Optional) Skip Assigning FileSystem Group. Required for platforms such as Openshift that require IDs to not be set, as it injects a fixed randomized ID per namespace into all pods.
	// +optional
	// +kubebuilder:validation:Optional
	SkipFSGroup bool `json:"skipFSGroup,omitempty"`

	// (Optional) Dragonfly Service configuration
	// +optional
	// +kubebuilder:validation:Optional
	ServiceSpec *ServiceSpec `json:"serviceSpec,omitempty"`

	// (Optional) Dragonfly pod init containers
	// +optional
	// +kubebuilder:validation:Optional
	InitContainers []corev1.Container `json:"initContainers,omitempty"`

	// (Optional) Labels and annotations to add to all owned resources (StatefulSet, Service, PDB, etc).
	// +optional
	// +kubebuilder:validation:Optional
	OwnedObjectsMetadata *MetadataSpec `json:"ownedObjectsMetadata,omitempty"`

	// (Optional) When enabled, adds a custom readiness gate to pods that prevents
	// them from being considered Ready until replication is fully synced.
	// Protects against data loss during external node drains.
	// WARNING: Enabling this on an existing cluster will trigger a rolling update.
	// +optional
	// +kubebuilder:validation:Optional
	EnableReplicationReadinessGate bool `json:"enableReplicationReadinessGate,omitempty"`

	// (Optional) Dragonfly Pod Disruption Budget configuration
	// +optional
	// +kubebuilder:validation:Optional
	Pdb *PdbSpec `json:"pdb,omitempty"`

	// Custom ConfigMap providing key "liveness-check.sh" to override the default liveness probe.
	// An additionalVolumes entry named "liveness-probe" takes precedence.
	// +optional
	CustomLivenessProbeConfigMap *corev1.LocalObjectReference `json:"customLivenessProbeConfigMap,omitempty"`

	// Custom ConfigMap providing key "readiness-check.sh" to override the default readiness probe.
	// An additionalVolumes entry named "readiness-probe" takes precedence.
	// +optional
	CustomReadinessProbeConfigMap *corev1.LocalObjectReference `json:"customReadinessProbeConfigMap,omitempty"`

	// Custom ConfigMap providing key "startup-check.sh" to override the default startup probe.
	// An additionalVolumes entry named "startup-probe" takes precedence.
	// +optional
	CustomStartupProbeConfigMap *corev1.LocalObjectReference `json:"customStartupProbeConfigMap,omitempty"`
}

// PdbSpec defines the desired state of the PodDisruptionBudget
// +kubebuilder:validation:XValidation:rule="!(has(self.minAvailable) && has(self.maxUnavailable))",message="minAvailable and maxUnavailable cannot be both set"
type PdbSpec struct {
	// (Optional) Whether the operator creates a PodDisruptionBudget for this
	// instance. Defaults to true. Set false to manage disruption budgets
	// outside the operator, for example one budget for the master pod and
	// another for the replicas: the operator's budget selects every pod, and a
	// pod selected by more than one budget cannot be evicted at all.
	// +optional
	// +kubebuilder:validation:Optional
	Enabled *bool `json:"enabled,omitempty"`

	// (Optional) Minimum number of Dragonfly pods that must be available during voluntary disruptions.
	// Accepts an absolute number (e.g. "1") or a percentage of total pods (e.g. "25%").
	// Cannot be used together with MaxUnavailable; only one of minAvailable or maxUnavailable should be set.
	// +optional
	// +kubebuilder:validation:Optional
	MinAvailable *intstr.IntOrString `json:"minAvailable,omitempty"`

	// (Optional) Maximum number of Dragonfly pods that can be unavailable during voluntary disruptions.
	// Accepts an absolute number (e.g. "1") or a percentage of total pods (e.g. "25%").
	// Cannot be used together with MinAvailable; only one of maxUnavailable or minAvailable should be set.
	// +optional
	// +kubebuilder:validation:Optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`
}

// PdbEnabled reports whether the operator should manage a PodDisruptionBudget
// for this instance: unset means enabled.
func (in *PdbSpec) PdbEnabled() bool {
	return in == nil || in.Enabled == nil || *in.Enabled
}

type MetadataSpec struct {
	Annotations map[string]string `json:"annotations,omitempty"`
	Labels      map[string]string `json:"labels,omitempty"`
}

type ServiceSpec struct {
	// (Optional) Dragonfly Service type
	// +optional
	// +kubebuilder:validation:Optional
	Type corev1.ServiceType `json:"type,omitempty"`

	// (Optional) Dragonfly Service name
	// +optional
	// +kubebuilder:validation:Optional
	Name string `json:"name,omitempty"`

	// (Optional) Dragonfly Service nodePort
	// +optional
	// +kubebuilder:validation:Optional
	NodePort int32 `json:"nodePort,omitempty"`

	// (Optional) Dragonfly Service Annotations
	// +optional
	// +kubebuilder:validation:Optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// (Optional) Dragonfly Service Labels
	// +optional
	// +kubebuilder:validation:Optional
	Labels map[string]string `json:"labels,omitempty"`
}

type Tiering struct {
	// (Optional) Dragonfly PVC spec for cache tiering configuration
	// +optional
	// +kubebuilder:validation:Optional
	PersistentVolumeClaimSpec *corev1.PersistentVolumeClaimSpec `json:"persistentVolumeClaimSpec,omitempty"`
}

type Snapshot struct {
	// (Optional) The path to the snapshot directory
	// This can also be an S3 URI with the prefix `s3://` when
	// using S3 as the snapshot backend
	// +optional
	// +kubebuilder:validation:Optional
	Dir string `json:"dir,omitempty"`

	// (Optional) Dragonfly snapshot schedule
	// +optional
	// +kubebuilder:validation:Optional
	Cron string `json:"cron,omitempty"`

	// (Optional) Enable snapshot on master only
	// +optional
	// +kubebuilder:validation:Optional
	EnableOnMasterOnly bool `json:"enableOnMasterOnly,omitempty"`

	// (Optional) Dragonfly PVC spec
	// +optional
	// +kubebuilder:validation:Optional
	PersistentVolumeClaimSpec *corev1.PersistentVolumeClaimSpec `json:"persistentVolumeClaimSpec,omitempty"`

	// (Optional) Name of an existing PVC to use for Dragonfly snapshots
	// +optional
	// +kubebuilder:validation:Optional
	ExistingPersistentVolumeClaimName string `json:"existingPersistentVolumeClaimName,omitempty"`
}

type Authentication struct {
	// (Optional) Dragonfly Password from Secret as a reference to a specific key
	// +optional
	PasswordFromSecret *corev1.SecretKeySelector `json:"passwordFromSecret,omitempty"`

	// (Optional) If specified, the Dragonfly instance will check if the
	// client certificate is signed by this CA. Server TLS must be enabled for this.
	// +optional
	ClientCaCertSecret *corev1.SecretKeySelector `json:"clientCaCertSecret,omitempty"`

	// (Optional) Authenticate clients against an LDAP directory. The operator
	// adds an auth sidecar container to every Dragonfly pod and makes Dragonfly
	// delegate AUTH to it.
	// Requires a Dragonfly image that supports the --auth_validate flags.
	// +optional
	LDAP *LDAPAuthentication `json:"ldap,omitempty"`
}

// LDAPAuthentication configures the auth sidecar, which validates credentials
// by searching the directory for the user and binding as the entry it finds.
// +kubebuilder:validation:XValidation:rule="has(self.tlsCertSecret) == has(self.tlsKeySecret)",message="tlsCertSecret and tlsKeySecret must be set together"
// +kubebuilder:validation:XValidation:rule="!has(self.groupMappings) || size(self.groupMappings) == 0 || has(self.configFromSecret) || (has(self.groupSearchBaseDN) && size(self.groupSearchBaseDN) > 0)",message="groupSearchBaseDN is required when groupMappings is set without configFromSecret"
// +kubebuilder:validation:XValidation:rule="has(self.configFromSecret) || (has(self.servers) && has(self.searchBindDN) && has(self.searchBindPasswordFromSecret) && has(self.userSearchBaseDN))",message="servers, searchBindDN, searchBindPasswordFromSecret and userSearchBaseDN are required without configFromSecret"
type LDAPAuthentication struct {
	// (Optional) Secret in the namespace of the Dragonfly instance holding
	// LDAP settings shared by several instances. Fields set in
	// this spec take precedence over the Secret.
	// +optional
	// +kubebuilder:validation:XValidation:rule="size(self.name) > 0",message="name is required"
	ConfigFromSecret *corev1.LocalObjectReference `json:"configFromSecret,omitempty"`

	// (Optional) Image of the auth sidecar container. Defaults to the image
	// published with the operator release,
	// ghcr.io/dragonflydb/operator-auth-sidecar:<operator version>.
	// +optional
	Image string `json:"image,omitempty"`

	// (Optional) Settings of the HTTP server Dragonfly sends AUTH requests to.
	// +optional
	HTTP *LDAPAuthenticationHTTP `json:"http,omitempty"`

	// URLs of the LDAP servers, using the ldap:// or ldaps:// scheme.
	// Exactly one server is supported. Required without configFromSecret.
	// +optional
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1
	// +kubebuilder:validation:items:Pattern=`^ldaps?://.+`
	Servers []string `json:"servers,omitempty"`

	// (Optional) Timeout for connecting to the LDAP server. Defaults to 10s.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="must be greater than zero"
	TimeoutConnection *metav1.Duration `json:"timeoutConnection,omitempty"`

	// (Optional) Time limit of an LDAP search, at least 1s. Defaults to 10s.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1s')",message="must be at least one second"
	TimeoutLDAPOperation *metav1.Duration `json:"timeoutLDAPOperation,omitempty"`

	// (Optional) Upgrade ldap:// connections with StartTLS. Defaults to false.
	// +optional
	UseStartTLS *bool `json:"useStartTLS,omitempty"`

	// (Optional) PEM encoded CA certificate used to verify the LDAP server,
	// as a reference to a specific Secret key. It is trusted in addition to
	// the system roots.
	// +optional
	TLSCACertSecret *corev1.SecretKeySelector `json:"tlsCACertSecret,omitempty"`

	// (Optional) PEM encoded client certificate presented to the LDAP server,
	// as a reference to a specific Secret key. Requires tlsKeySecret.
	// +optional
	TLSCertSecret *corev1.SecretKeySelector `json:"tlsCertSecret,omitempty"`

	// (Optional) PEM encoded private key of the client certificate, as a
	// reference to a specific Secret key. Requires tlsCertSecret.
	// +optional
	TLSKeySecret *corev1.SecretKeySelector `json:"tlsKeySecret,omitempty"`

	// DN the sidecar binds as to search for users and groups.
	// Required without configFromSecret.
	// +optional
	// +kubebuilder:validation:MinLength=1
	SearchBindDN string `json:"searchBindDN,omitempty"`

	// Password of searchBindDN, as a reference to a specific Secret key.
	// Required without configFromSecret.
	// +optional
	SearchBindPasswordFromSecret *corev1.SecretKeySelector `json:"searchBindPasswordFromSecret,omitempty"`

	// Base DN of the user search. Required without configFromSecret.
	// +optional
	// +kubebuilder:validation:MinLength=1
	UserSearchBaseDN string `json:"userSearchBaseDN,omitempty"`

	// (Optional) LDAP filter that user entries must match.
	// Defaults to (objectClass=*).
	// +optional
	UserSearchFilter string `json:"userSearchFilter,omitempty"`

	// (Optional) Attribute compared with the username. Defaults to uid.
	// +optional
	UserSearchAttribute string `json:"userSearchAttribute,omitempty"`

	// (Optional) Attribute holding the DN of a user entry. Defaults to entryDN.
	// +optional
	UserSearchDNAttribute string `json:"userSearchDNAttribute,omitempty"`

	// (Optional) Scope of the user search. Defaults to sub.
	// +optional
	// +kubebuilder:validation:Enum=base;one;sub
	UserSearchScope string `json:"userSearchScope,omitempty"`

	// (Optional) Maps LDAP groups to Dragonfly ACL users. When set, a user is
	// authenticated as the aclUser of the first mapping whose group it is a
	// member of, and rejected when no mapping matches. When unset, the LDAP
	// username is used as the ACL user.
	// +optional
	GroupMappings []LDAPGroupMapping `json:"groupMappings,omitempty"`

	// (Optional) Base DN of the group search. Required with groupMappings,
	// unless configFromSecret provides it.
	// +optional
	GroupSearchBaseDN string `json:"groupSearchBaseDN,omitempty"`

	// (Optional) LDAP filter that group entries must match.
	// Defaults to (objectClass=*).
	// +optional
	GroupSearchFilter string `json:"groupSearchFilter,omitempty"`

	// (Optional) Group attribute compared with the DN of the user.
	// Defaults to member.
	// +optional
	GroupSearchAttribute string `json:"groupSearchAttribute,omitempty"`

	// (Optional) Attribute holding the DN of a group entry. Defaults to entryDN.
	// +optional
	GroupSearchDNAttribute string `json:"groupSearchDNAttribute,omitempty"`

	// (Optional) Scope of the group search. Defaults to sub.
	// +optional
	// +kubebuilder:validation:Enum=base;one;sub
	GroupSearchScope string `json:"groupSearchScope,omitempty"`

	// (Optional) Auth sidecar container resource limits.
	// +optional
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`
}

// LDAPAuthenticationHTTP configures the HTTP server of the auth sidecar. The
// port is managed by the operator.
type LDAPAuthenticationHTTP struct {
	// (Optional) Time allowed to read the request headers. Defaults to 5s.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="must be greater than zero"
	ReadHeaderTimeout *metav1.Duration `json:"readHeaderTimeout,omitempty"`

	// (Optional) Time allowed to read the whole request. Defaults to 10s.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="must be greater than zero"
	ReadTimeout *metav1.Duration `json:"readTimeout,omitempty"`

	// (Optional) Time allowed to write the response. Defaults to 10s.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="must be greater than zero"
	WriteTimeout *metav1.Duration `json:"writeTimeout,omitempty"`

	// (Optional) Time an idle keep-alive connection is kept open.
	// Defaults to 10s.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="must be greater than zero"
	IdleTimeout *metav1.Duration `json:"idleTimeout,omitempty"`

	// (Optional) Time allowed for in-flight requests to finish on shutdown.
	// Defaults to 10s.
	// +optional
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="must be greater than zero"
	ShutdownTimeout *metav1.Duration `json:"shutdownTimeout,omitempty"`
}

// LDAPGroupMapping maps the members of an LDAP group to a Dragonfly ACL user.
type LDAPGroupMapping struct {
	// DN of the LDAP group.
	// +kubebuilder:validation:MinLength=1
	GroupDN string `json:"groupDN"`

	// Dragonfly ACL user the members of the group are authenticated as.
	// +kubebuilder:validation:MinLength=1
	ACLUser string `json:"aclUser"`
}

// DragonflyStatus defines the observed state of Dragonfly
type DragonflyStatus struct {
	// INSERT ADDITIONAL STATUS FIELD - define observed state of cluster
	// Important: Run "make" to regenerate code after modifying this file

	// Status of the Dragonfly Instance
	// It can be one of the following:
	// - "Ready": The Dragonfly instance is ready to serve requests
	// - "NotReady": The Dragonfly instance was ready but has no healthy master
	// - "Configuring": The controller is updating the master of the Dragonfly instance
	// - "RollingUpdate": The Dragonfly instance pods are being updated to a new version
	// - "ResourcesCreated": The Dragonfly instance resources were created but not yet configured
	Phase string `json:"phase,omitempty"`

	// TODO: remove this in a future release.
	// IsRollingUpdate is true if the Dragonfly instance is being updated
	IsRollingUpdate bool `json:"isRollingUpdate,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase",description="The current phase of the Dragonfly cluster"
//+kubebuilder:printcolumn:name="Rolling Update",type="boolean",JSONPath=".status.isRollingUpdate",description="Indicates if a rolling update is in progress"
//+kubebuilder:printcolumn:name="Replicas",type="integer",JSONPath=".spec.replicas",description="Number of replicas"

// Dragonfly is the Schema for the dragonflies API
type Dragonfly struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   DragonflySpec   `json:"spec,omitempty"`
	Status DragonflyStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// DragonflyList contains a list of Dragonfly
type DragonflyList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Dragonfly `json:"items"`
}

func init() {
	SchemeBuilder.Register(&Dragonfly{}, &DragonflyList{})
}
