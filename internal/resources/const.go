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

import "fmt"

const (
	// DragonflyPortName is the name of the port on which the Dragonfly instance listens
	DragonflyPortName = "redis"
	// DragonflyPort is the port on which Dragonfly listens
	DragonflyPort = 6379

	DragonflyAdminPortName = "admin"
	// DragonflyAdminPort is the admin port on which Dragonfly listens
	// IMPORTANT: This port should not be opened to non trusted networks.
	DragonflyAdminPort = 9999

	MemcachedPortName = "memcached"
	MemcachedPortArg  = "--memcached_port"

	DragonflyContainerName = "dragonfly"

	// PreStopDelaySeconds keeps a terminating Dragonfly serving, and its replication
	// link up, until the operator has handed the master over with REPLTAKEOVER: a role
	// probe of at most 2s plus REPLTAKEOVER's 5s timeout, with headroom for the
	// reconcile. The hook runs inside the container, so it ends as soon as the
	// taken-over master exits. It execs `sleep`, which the image must provide, and it
	// delays the deletion of every other pod, replicas included, by up to this long.
	PreStopDelaySeconds = 10

	// DefaultTerminationGracePeriodSeconds is the Kubernetes default of 30s plus the
	// preStop delay, so Dragonfly keeps its full budget for the shutdown snapshot. It
	// applies when spec.terminationGracePeriodSeconds is unset; a value set there is the
	// whole budget, preStop delay included, as Kubernetes counts it.
	DefaultTerminationGracePeriodSeconds = 30 + PreStopDelaySeconds

	AclVolumeName = "dragonfly-acl"
	AclDir        = "/var/lib/dragonfly"
	AclFileName   = "dragonfly.acl"
	AclFileArg    = "--aclfile"

	SnapshotsVolumeName = "df"
	SnapshotsDir        = "/dragonfly/snapshots"
	SnapshotsDirArg     = "--dir"
	SnapshotsCronArg    = "--snapshot_cron"

	TLSVolumeName       = "dragonfly-tls"
	TLSDir              = "/etc/dragonfly-tls"
	TLSCACertPathArg    = "--tls_ca_cert_file"
	TLSCACertDir        = "/etc/dragonfly/tls"
	TLSCACertFileName   = "ca.crt"
	TLSCACertVolumeName = "client-ca-cert"
	TLSCertPathArg      = "--tls_cert_file"
	TLSCertFileName     = "tls.crt"
	TLSKeyPathArg       = "--tls_key_file"
	TLSKeyFileName      = "tls.key"
	TLSArg              = "--tls"
	NoTLSOnAdminPortArg = "--no_tls_on_admin_port"

	AuthSidecarContainerName = "auth-sidecar"
	AuthSidecarImage         = "ghcr.io/dragonflydb/operator-auth-sidecar"
	AuthSidecarPort          = 8080
	AuthValidateArg          = "--auth_validate"
	AuthValidateURLArg       = "--auth_validate_url"

	// DragonflyOperatorName is the name of the operator
	DragonflyOperatorName = "dragonfly-operator"

	// DragonflyImage is the default image of the Dragonfly to use
	DragonflyImage = "docker.dragonflydb.io/dragonflydb/dragonfly"

	// Recommended Kubernetes Application Labels
	// KubernetesAppNameLabel is the name of the application
	KubernetesAppNameLabelKey = "app.kubernetes.io/name"
	KubernetesAppName         = "dragonfly"

	// KubernetesAppVersionLabel is the version of the application
	KubernetesAppVersionLabelKey = "app.kubernetes.io/version"

	// KubernetesAppComponentLabel is the component of the application
	KubernetesAppComponentLabelKey = "app.kubernetes.io/component"
	KubernetesAppComponent         = "dragonfly"

	KubernetesAppInstanceLabelKey = "app.kubernetes.io/instance"

	// KubernetesManagedByLabel is the tool being used to manage the operation of an application
	KubernetesManagedByLabelKey = "app.kubernetes.io/managed-by"

	// KubernetesPartOfLabel is the name of a higher level application this one is part of
	KubernetesPartOfLabelKey = "app.kubernetes.io/part-of"
	KubernetesPartOf         = "dragonfly"

	MasterIpLabelKey      = "master-ip"
	DragonflyNameLabelKey = "app"

	MasterIpAnnotationKey = "operator.dragonflydb.io/masterIP"

	// PromotingFromAnnotationKey marks a pod the operator is about to promote to master,
	// with the old master's pod name as value (empty without one). It is written before
	// REPLTAKEOVER or SLAVE OF NO ONE and removed once the pod is labeled master, so an
	// operator that restarts in between adopts that pod instead of electing again.
	PromotingFromAnnotationKey = "operator.dragonflydb.io/promoting-from"

	// PromotingContainerAnnotationKey and PromotingSinceAnnotationKey bind the promotion
	// mark to one run of the pod's Dragonfly process: the dragonfly container's ID and
	// the time the mark was written (RFC 3339). A marked pod whose container was replaced,
	// or whose process started after the mark, restarted, possibly empty, and is never
	// adopted as master.
	PromotingContainerAnnotationKey = "operator.dragonflydb.io/promoting-container"
	PromotingSinceAnnotationKey     = "operator.dragonflydb.io/promoting-since"

	RoleLabelKey = "role"

	Master = "master"

	Replica = "replica"

	ReplicationReadyConditionType = "dragonflydb.io/replication-ready"

	// Probe ConfigMap suffixes — appended to df.Name
	LivenessProbeConfigMapSuffix  = "liveness-probe"
	ReadinessProbeConfigMapSuffix = "readiness-probe"
	StartupProbeConfigMapSuffix   = "startup-probe"

	// Script keys — must match the filename in the ConfigMap data
	LivenessScriptKey  = "liveness-check.sh"
	ReadinessScriptKey = "readiness-check.sh"
	StartupScriptKey   = "startup-check.sh"

	// ProbeMountPath is the directory where all probe scripts are mounted
	ProbeMountPath = "/etc/dragonfly/probes"

	// Volume names for the three probe ConfigMaps
	LivenessProbeVolumeName  = "liveness-probe"
	ReadinessProbeVolumeName = "readiness-probe"
	StartupProbeVolumeName   = "startup-probe"
)

var DefaultDragonflyArgs = []string{
	"--alsologtostderr",
	"--break_replication_on_master_restart=true",
	"--primary_port_http_enabled=false",
	fmt.Sprintf("--admin_port=%d", DragonflyAdminPort),
	"--admin_nopass",
}
