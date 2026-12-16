// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/runtime"
)

// ---------------------------------------------------------------------------
// Reusable building blocks
// ---------------------------------------------------------------------------

// ComponentArg is a native component command-line argument without its leading
// double dash.
type ComponentArg struct {
	// Name is the component's flag name.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Value is the literal string passed to the flag, including an empty value.
	Value string `json:"value"`
}

// ComponentEnv supplies a literal container environment value. Workload Secrets
// and ConfigMaps cannot be referenced by these static Pods.
type ComponentEnv struct {
	// Name identifies the environment variable.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Value is passed literally; valueFrom is not supported.
	Value string `json:"value"`
}

// HostPathMount exposes a host file or directory to a static-Pod container.
type HostPathMount struct {
	// HostPath is the absolute source path on each control plane host.
	// +kubebuilder:validation:Pattern=`^/`
	HostPath string `json:"hostPath"`

	// MountPath is the absolute path visible inside the container.
	// +kubebuilder:validation:Pattern=`^/`
	MountPath string `json:"mountPath"`

	// Name identifies the volume within the Pod.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// PathType controls checks on hostPath. Omission performs no type check.
	// +optional
	// +kubebuilder:validation:Enum="";DirectoryOrCreate;Directory;FileOrCreate;File;Socket;CharDevice;BlockDevice
	PathType string `json:"pathType,omitempty"`

	// ReadOnly mounts the source without container write access when true.
	// +optional
	ReadOnly *bool `json:"readOnly,omitempty"`
}

// ConfigMapKeyReference selects a key from a management-cluster ConfigMap.
type ConfigMapKeyReference struct {
	// Key is the name of the data entry to read from the referenced object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	Key string `json:"key"`

	// Name is the object's name in that namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Namespace is the namespace containing the referenced object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`
}

// SecretKeyReference selects a key from a management-cluster Secret.
type SecretKeyReference struct {
	// Key is the name of the data entry to read from the referenced object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	Key string `json:"key"`

	// Name is the object's name in that namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Namespace is the namespace containing the referenced object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`
}

// SecretObjectReference identifies a management-cluster Secret by name and
// namespace.
type SecretObjectReference struct {
	// Name is the object's name in that namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Namespace is the namespace containing the referenced object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	Namespace string `json:"namespace"`
}

// APIResource identifies Kubernetes storage by group and plural resource name.
type APIResource struct {
	// Group is the exact API group. The empty string selects core resources.
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9.]*[a-z0-9])?)?$`
	Group string `json:"group"`

	// Resource is the plural resource name, without a subresource or selector.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9]*$`
	Resource string `json:"resource"`
}

// ---------------------------------------------------------------------------
// spec.certificates
// ---------------------------------------------------------------------------

// NVKEControlPlaneCertificates configures control plane host certificates.
type NVKEControlPlaneCertificates struct {
	// Renewal sets when host certificates are renewed.
	// +optional
	Renewal CertificateRenewal `json:"renewal,omitempty,omitzero"`
}

// CertificateRenewal configures automatic host certificate renewal.
type CertificateRenewal struct {
	// BeforePercentage is the percentage of the issued certificate's lifetime
	// remaining when renewal becomes due.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=20
	BeforePercentage *int32 `json:"beforePercentage,omitempty"`
}

// ---------------------------------------------------------------------------
// spec.hostCustomization
// ---------------------------------------------------------------------------

// HostCustomization writes files and runs commands before Kubernetes bootstrap.
// Changes to these settings replace Machines.
type HostCustomization struct {
	// CloudInit writes files and runs commands during first boot.
	// +optional
	CloudInit HostStage `json:"cloudInit,omitempty,omitzero"`

	// PreBootstrap runs through authenticated agent calls after first-boot
	// preparation and before Kubernetes bootstrapping.
	// +optional
	PreBootstrap HostStage `json:"preBootstrap,omitempty,omitzero"`
}

// HostStage is the set of files and commands applied at one customization stage.
type HostStage struct {
	// Commands contains shell command strings in execution order.
	// +optional
	// +listType=atomic
	Commands []string `json:"commands,omitempty"`

	// Files is the set of complete file contents to write for this stage.
	// +optional
	// +listType=map
	// +listMapKey=path
	Files []HostFile `json:"files,omitempty"`
}

// HostFile writes complete content at one host path. Exactly one content source
// must be selected.
// +kubebuilder:validation:XValidation:rule="has(self.content) != has(self.contentFrom)",message="select exactly one of content and contentFrom"
type HostFile struct {
	// Content is literal content, including an empty file.
	// +optional
	Content *string `json:"content,omitempty"`

	// ContentFrom resolves a key from an immutable management-cluster object.
	// +optional
	ContentFrom *HostFileContentFrom `json:"contentFrom,omitempty"`

	// Owner is the Unix owner:group for the file.
	// +kubebuilder:validation:MinLength=1
	Owner string `json:"owner"`

	// Path is the absolute destination on the host.
	// +kubebuilder:validation:Pattern=`^/`
	Path string `json:"path"`

	// Permissions is a quoted four-digit octal mode such as 0600.
	// +kubebuilder:validation:Pattern=`^0[0-7]{3}$`
	Permissions string `json:"permissions"`
}

// HostFileContentFrom selects a ConfigMap or Secret key for a host file.
// +kubebuilder:validation:XValidation:rule="has(self.configMapKeyRef) != has(self.secretKeyRef)",message="select exactly one ConfigMap or Secret key reference"
type HostFileContentFrom struct {
	// ConfigMapKeyRef selects a key containing non-secret file content.
	// +optional
	ConfigMapKeyRef *ConfigMapKeyReference `json:"configMapKeyRef,omitempty"`

	// SecretKeyRef selects a Secret key containing the file contents.
	// +optional
	SecretKeyRef *SecretKeyReference `json:"secretKeyRef,omitempty"`
}

// ---------------------------------------------------------------------------
// spec.kubernetesConfig
// ---------------------------------------------------------------------------

// KubernetesConfig configures Kubernetes control plane components and CoreDNS.
type KubernetesConfig struct {
	// APIServer configures the API server, authentication, encryption, and
	// auditing.
	// +optional
	// +kubebuilder:default={}
	APIServer KubernetesAPIServer `json:"apiServer,omitempty,omitzero"`

	// ControllerManager configures the controller-manager static Pod.
	// +optional
	ControllerManager KubernetesComponent `json:"controllerManager,omitempty,omitzero"`

	// Scheduler configures the scheduler static Pod.
	// +optional
	Scheduler KubernetesComponent `json:"scheduler,omitempty,omitzero"`

	// CoreDNS configures the CoreDNS deployment.
	// +optional
	CoreDNS CoreDNS `json:"coreDNS,omitempty,omitzero"`

	// Etcd configures managed etcd.
	// +optional
	Etcd Etcd `json:"etcd,omitempty,omitzero"`

	// Kubelet configures the kubelet on control plane hosts.
	// +optional
	Kubelet Kubelet `json:"kubelet,omitempty,omitzero"`

	// ImageRepository is the fallback registry/repository prefix for component
	// images.
	// +optional
	// +kubebuilder:default="registry.k8s.io"
	ImageRepository string `json:"imageRepository,omitempty"`
}

// KubernetesComponent holds the common static-Pod component settings.
type KubernetesComponent struct {
	// ExtraArgs supplies native string-valued arguments to the component.
	// +optional
	// +listType=atomic
	ExtraArgs []ComponentArg `json:"extraArgs,omitempty"`

	// ExtraEnvs supplies environment variables for the main container.
	// +optional
	// +listType=map
	// +listMapKey=name
	ExtraEnvs []ComponentEnv `json:"extraEnvs,omitempty"`

	// ExtraVolumes mounts host paths on the pod.
	// +optional
	// +listType=map
	// +listMapKey=name
	ExtraVolumes []HostPathMount `json:"extraVolumes,omitempty"`

	// ImageRepository overrides kubernetesConfig.imageRepository for this
	// component.
	// +optional
	ImageRepository string `json:"imageRepository,omitempty"`
}

// KubernetesAPIServer configures the API server static Pod and its features.
type KubernetesAPIServer struct {
	// Audit configures API request audit logs.
	// +optional
	// +kubebuilder:default={}
	Audit APIServerAudit `json:"audit,omitempty,omitzero"`

	// AuthenticationConfig is a native apiserver.config.k8s.io/v1
	// AuthenticationConfiguration object. Only apiVersion and kind are
	// schema-validated; all other fields are preserved.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:XValidation:rule="has(self.apiVersion) && self.apiVersion == 'apiserver.config.k8s.io/v1'",message="authenticationConfig must use apiserver.config.k8s.io/v1"
	// +kubebuilder:validation:XValidation:rule="has(self.kind) && self.kind == 'AuthenticationConfiguration'",message="authenticationConfig must have kind AuthenticationConfiguration"
	AuthenticationConfig *runtime.RawExtension `json:"authenticationConfig,omitempty"`

	// CertSANs adds serving-certificate names.
	// +optional
	// +listType=set
	CertSANs []string `json:"certSANs,omitempty"`

	// Encryption manages API-object encryption at rest on etcd.
	// +optional
	// +kubebuilder:default={}
	Encryption APIServerEncryption `json:"encryption,omitempty,omitzero"`

	// ExtraArgs supplies native string-valued arguments to the API server.
	// +optional
	// +listType=atomic
	ExtraArgs []ComponentArg `json:"extraArgs,omitempty"`

	// ExtraEnvs supplies environment variables for the main container.
	// +optional
	// +listType=map
	// +listMapKey=name
	ExtraEnvs []ComponentEnv `json:"extraEnvs,omitempty"`

	// ExtraVolumes mounts host paths on the pod.
	// +optional
	// +listType=map
	// +listMapKey=name
	ExtraVolumes []HostPathMount `json:"extraVolumes,omitempty"`

	// ImageRepository overrides kubernetesConfig.imageRepository for this
	// component.
	// +optional
	ImageRepository string `json:"imageRepository,omitempty"`

	// ProtectSystemNamespace rejects the "system:" prefix in final usernames
	// and groups for every JWT issuer.
	// +optional
	// +kubebuilder:default=true
	ProtectSystemNamespace *bool `json:"protectSystemNamespace,omitempty"`
}

// APIServerAudit configures API request audit logging.
type APIServerAudit struct {
	// Disable turns off provider-managed auditing.
	// +optional
	// +kubebuilder:default=false
	Disable *bool `json:"disable,omitempty"`

	// Log selects file or stdout output and controls audit log formatting.
	// Omitting log uses file logging with the file defaults. Setting mode or
	// format without an output requires an explicit file: {} or stdout: {}.
	// +optional
	// +kubebuilder:default={file: {}}
	Log AuditLog `json:"log,omitempty,omitzero"`

	// Policy is a native Kubernetes audit Policy object. Unknown fields and
	// rule order are preserved.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	Policy *runtime.RawExtension `json:"policy,omitempty"`
}

// AuditLog selects audit output and controls formatting and delivery.
// +kubebuilder:validation:XValidation:rule="has(self.file) != has(self.stdout)",message="select exactly one of file and stdout audit outputs"
type AuditLog struct {
	// File writes an audit log on each control plane host.
	// +optional
	File *AuditLogFile `json:"file,omitempty"`

	// Format selects the native audit serialization format.
	// +optional
	// +kubebuilder:validation:Enum=json;legacy
	// +kubebuilder:default=json
	Format string `json:"format,omitempty"`

	// Mode controls audit event delivery.
	// +optional
	// +kubebuilder:validation:Enum=batch;blocking;blocking-strict
	// +kubebuilder:default=blocking
	Mode string `json:"mode,omitempty"`

	// Stdout writes audit events to the API-server container's standard output.
	// +optional
	Stdout *AuditLogStdout `json:"stdout,omitempty"`
}

// AuditLogFile configures host-file audit output.
type AuditLogFile struct {
	// Compress compresses rotated log files.
	// +optional
	// +kubebuilder:default=false
	Compress *bool `json:"compress,omitempty"`

	// MaxAgeDays is the maximum age in days of rotated log files.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=30
	MaxAgeDays *int32 `json:"maxAgeDays,omitempty"`

	// MaxBackups is the maximum number of rotated log files to retain.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=10
	MaxBackups *int32 `json:"maxBackups,omitempty"`

	// MaxSizeMB is the log file size in megabytes that triggers rotation.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=100
	MaxSizeMB *int32 `json:"maxSizeMB,omitempty"`

	// Path is the absolute host log path.
	// +optional
	// +kubebuilder:validation:Pattern=`^/`
	// +kubebuilder:default="/var/log/kubernetes/audit.log"
	Path string `json:"path,omitempty"`
}

// AuditLogStdout writes audit events to standard output.
type AuditLogStdout struct{}

// APIServerEncryption manages API-object encryption at rest.
type APIServerEncryption struct {
	// Disabled opts out at creation. Encryption cannot be disabled after it has
	// been enabled.
	// +optional
	// +kubebuilder:default=false
	// +kubebuilder:validation:XValidation:rule="oldSelf || !self",message="encryption cannot be disabled after it has been enabled"
	Disabled *bool `json:"disabled,omitempty"`

	// Resources selects the Kubernetes object types encrypted in etcd. This set
	// cannot change after creation.
	// +optional
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=7
	// +kubebuilder:validation:items:Enum=secrets;configmaps;persistentvolumeclaims;persistentvolumes;serviceaccounts;events;services
	// +kubebuilder:default={secrets,configmaps,persistentvolumeclaims,persistentvolumes,serviceaccounts,events,services}
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="encrypted resource selection is immutable"
	Resources []string `json:"resources,omitempty"`

	// Secretbox configures the keys used for secretbox encryption.
	// +optional
	// +kubebuilder:default={}
	Secretbox EncryptionSecretbox `json:"secretbox,omitempty,omitzero"`
}

// EncryptionSecretbox configures secretbox encryption keys.
type EncryptionSecretbox struct {
	// KeyName names the desired encryption key and its entry in the managed
	// Secret.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	// +kubebuilder:default="key-1"
	KeyName string `json:"keyName,omitempty"`

	// KeySecretRef selects where the provider stores its encryption keys.
	// +optional
	KeySecretRef *SecretObjectReference `json:"keySecretRef,omitempty"`
}

// CoreDNS configures the CoreDNS deployment.
type CoreDNS struct {
	// ImageRepository overrides the CoreDNS image repository.
	// +optional
	ImageRepository string `json:"imageRepository,omitempty"`

	// ImageTag overrides the CoreDNS image tag.
	// +optional
	// +kubebuilder:validation:MinLength=1
	ImageTag string `json:"imageTag,omitempty"`
}

// Etcd configures managed etcd.
type Etcd struct {
	// Local configures stacked etcd on every control plane Machine.
	Local EtcdLocal `json:"local"`
}

// EtcdLocal configures stacked etcd.
type EtcdLocal struct {
	// DataDir is the absolute host directory containing etcd data.
	// +optional
	// +kubebuilder:validation:Pattern=`^/`
	DataDir string `json:"dataDir,omitempty"`

	// ExtraArgs supplies native etcd arguments.
	// +optional
	// +listType=atomic
	ExtraArgs []ComponentArg `json:"extraArgs,omitempty"`

	// ExtraEnvs supplies environment variables for the etcd container.
	// +optional
	// +listType=map
	// +listMapKey=name
	ExtraEnvs []ComponentEnv `json:"extraEnvs,omitempty"`

	// ImageRepository overrides the shared component repository.
	// +optional
	ImageRepository string `json:"imageRepository,omitempty"`

	// ImageTag overrides the etcd image tag selected for spec.version.
	// +optional
	// +kubebuilder:validation:MinLength=1
	ImageTag string `json:"imageTag,omitempty"`

	// Partitions assigns selected resources to separate etcd clusters. Names
	// and resource assignments are creation-only.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:XValidation:rule="self.transformMapEntry(i, p, {p.ports.client: true, p.ports.peer: true, p.ports.metrics: true}).size() == size(self) * 3",message="client, peer, and metrics ports must be unique across all partitions"
	// +kubebuilder:validation:XValidation:rule="!self.exists(p1, self.exists(p2, p1.name != p2.name && p1.resources.exists(r1, p2.resources.exists(r2, r1.group == r2.group && r1.resource == r2.resource))))",message="etcd partition resource assignments must be unique across partitions"
	Partitions []EtcdPartition `json:"partitions,omitempty"`
}

// EtcdPartition describes one additional stacked etcd cluster.
// +kubebuilder:validation:XValidation:rule="has(self.dataDir)",message="partitions require an explicit dataDir"
type EtcdPartition struct {
	// DataDir is the absolute host directory containing this cluster's data.
	// +optional
	// +kubebuilder:validation:Pattern=`^/`
	DataDir string `json:"dataDir,omitempty"`

	// ExtraArgs supplies native etcd arguments.
	// +optional
	// +listType=atomic
	ExtraArgs []ComponentArg `json:"extraArgs,omitempty"`

	// ExtraEnvs supplies environment variables for the etcd container.
	// +optional
	// +listType=map
	// +listMapKey=name
	ExtraEnvs []ComponentEnv `json:"extraEnvs,omitempty"`

	// ImageRepository overrides the shared component repository.
	// +optional
	ImageRepository string `json:"imageRepository,omitempty"`

	// ImageTag overrides the etcd image tag for this partition.
	// +optional
	// +kubebuilder:validation:MinLength=1
	ImageTag string `json:"imageTag,omitempty"`

	// Name identifies this cluster's manifests and member records. The name
	// "primary" is reserved for the default cluster.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self != 'primary'",message="primary is reserved for the default etcd cluster"
	Name string `json:"name"`

	// Ports assigns this partition's client, peer, and metrics listeners.
	Ports EtcdPartitionPorts `json:"ports"`

	// Resources selects built-in Kubernetes resources stored in this cluster.
	// +listType=map
	// +listMapKey=group
	// +listMapKey=resource
	// +kubebuilder:validation:MinItems=1
	Resources []APIResource `json:"resources"`
}

// EtcdPartitionPorts assigns a partition's listener ports.
// +kubebuilder:validation:XValidation:rule="self.client != self.peer && self.client != self.metrics && self.peer != self.metrics",message="partition client, peer, and metrics ports must be distinct"
// +kubebuilder:validation:XValidation:rule="[self.client, self.peer, self.metrics].all(port, !(port in [2379, 2380, 2381]))",message="partition ports must not use primary etcd ports 2379, 2380, or 2381"
type EtcdPartitionPorts struct {
	// Client receives API-server and etcd client requests.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Client int32 `json:"client"`

	// Metrics exposes this etcd instance's metrics and health listener.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Metrics int32 `json:"metrics"`

	// Peer receives replication and membership traffic from other members.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Peer int32 `json:"peer"`
}

// Kubelet configures the kubelet on control plane hosts.
type Kubelet struct {
	// Configuration is a native KubeletConfiguration object. Only kind is
	// schema-validated; all other fields are preserved.
	// +optional
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:XValidation:rule="has(self.kind) && self.kind == 'KubeletConfiguration'",message="configuration must have kind KubeletConfiguration"
	Configuration *runtime.RawExtension `json:"configuration,omitempty"`

	// ExtraArgs supplies kubelet flags.
	// +optional
	// +listType=atomic
	ExtraArgs []ComponentArg `json:"extraArgs,omitempty"`

	// Standalone prevents the CP machines from registering as Kubernetes Nodes.
	// +optional
	// +kubebuilder:default=false
	Standalone *bool `json:"standalone,omitempty"`
}

// ---------------------------------------------------------------------------
// spec.loadBalancer
// ---------------------------------------------------------------------------

// LoadBalancer selects how clients reach the Kubernetes API server. Select
// exactly one option; the selection cannot change after creation.
// +kubebuilder:validation:XValidation:rule="(has(self.kubeVIP) ? 1 : 0) + (has(self.external) ? 1 : 0) + (has(self.firstMachineIP) ? 1 : 0) == 1",message="select exactly one of kubeVIP, external, and firstMachineIP"
// +kubebuilder:validation:XValidation:rule="has(self.kubeVIP) == has(oldSelf.kubeVIP) && has(self.external) == has(oldSelf.external) && has(self.firstMachineIP) == has(oldSelf.firstMachineIP)",message="load-balancer ownership is immutable"
type LoadBalancer struct {
	// External uses spec.controlPlaneEndpoint from the owning Cluster.
	// +optional
	External *LoadBalancerExternal `json:"external,omitempty"`

	// FirstMachineIP uses the initializing Machine's address. Development only.
	// +optional
	FirstMachineIP *LoadBalancerFirstMachineIP `json:"firstMachineIP,omitempty"`

	// KubeVIP runs provider-managed active/active BGP kube-vip as a static Pod.
	// +optional
	KubeVIP *KubeVIP `json:"kubeVIP,omitempty"`
}

// LoadBalancerExternal selects an externally managed endpoint.
type LoadBalancerExternal struct{}

// LoadBalancerFirstMachineIP selects the initializing Machine's address.
type LoadBalancerFirstMachineIP struct{}

// KubeVIP configures provider-managed kube-vip.
type KubeVIP struct {
	// BGP configures the local ASN and the gateway peer.
	BGP KubeVIPBGP `json:"bgp"`

	// ExtraEnvs adds literal container environment variables. Names the provider
	// owns are rejected.
	// +optional
	// +listType=map
	// +listMapKey=name
	ExtraEnvs []KubeVIPEnv `json:"extraEnvs,omitempty"`

	// GracefulWithdrawal controls deliberate withdrawal before retirement.
	// +optional
	// +kubebuilder:default={}
	GracefulWithdrawal KubeVIPGracefulWithdrawal `json:"gracefulWithdrawal,omitempty,omitzero"`

	// HealthCheck probes the local API server's HTTPS /readyz endpoint.
	// +optional
	// +kubebuilder:default={}
	HealthCheck KubeVIPHealthCheck `json:"healthCheck,omitempty,omitzero"`

	// ImageRepository is the kube-vip image repository prefix.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:default="ghcr.io/kube-vip"
	ImageRepository string `json:"imageRepository,omitempty"`

	// ImageTag selects the kube-vip release.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:default="v1.2.4"
	ImageTag string `json:"imageTag,omitempty"`

	// VIP is the advertised IPv4 address and managed control plane endpoint. It
	// is immutable after creation.
	// +kubebuilder:validation:Format=ipv4
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="the managed VIP is immutable"
	VIP string `json:"vip"`
}

// KubeVIPEnv supplies an additional literal kube-vip environment value without
// overriding the provider's BGP, addressing, or health-check configuration.
type KubeVIPEnv struct {
	// Name identifies a non-reserved kube-vip environment variable.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:XValidation:rule="self != 'vip_arp'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'port'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'vip_nodename'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'vip_interface'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'vip_cidr'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'dns_mode'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'cp_enable'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'cp_namespace'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'svc_enable'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'svc_leasename'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'bgp_enable'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'address'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'bgp_peeraddress'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'bgp_peeras'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'bgp_as'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'bgp_routerid'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'bgp_sourceif'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'prometheus_server'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'control_plane_health_check_address'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'control_plane_health_check_period_seconds'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'control_plane_health_check_timeout_seconds'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'control_plane_health_check_failure_threshold'",message="the provider owns this kube-vip environment variable"
	// +kubebuilder:validation:XValidation:rule="self != 'control_plane_health_check_ca_path'",message="the provider owns this kube-vip environment variable"
	Name string `json:"name"`

	// Value is passed literally to the kube-vip container.
	Value string `json:"value"`
}

// KubeVIPBGP configures BGP advertisement of the virtual IP.
type KubeVIPBGP struct {
	// LocalASN is the nonzero ASN advertised by kube-vip.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	LocalASN int64 `json:"localASN"`

	// Peers configures the host's gateway BGP peer. Exactly one entry.
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1
	Peers []KubeVIPBGPPeer `json:"peers"`
}

// KubeVIPBGPPeer discovers its address per host and selects one peer ASN source.
// +kubebuilder:validation:XValidation:rule="has(self.asn) != has(self.asnFrom)",message="select exactly one of asn and asnFrom"
type KubeVIPBGPPeer struct {
	// AddressFrom selects per-host gateway discovery.
	AddressFrom KubeVIPBGPPeerAddressFrom `json:"addressFrom"`

	// ASN supplies a nonzero static peer ASN.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=4294967295
	ASN *int64 `json:"asn,omitempty"`

	// ASNFrom obtains the peer ASN dynamically.
	// +optional
	ASNFrom *KubeVIPBGPPeerASNFrom `json:"asnFrom,omitempty"`
}

// KubeVIPBGPPeerAddressFrom selects per-host gateway discovery.
type KubeVIPBGPPeerAddressFrom struct {
	// DefaultGateway selects the host's default gateway as the BGP peer.
	DefaultGateway KubeVIPBGPPeerDefaultGateway `json:"defaultGateway"`
}

// KubeVIPBGPPeerDefaultGateway selects the host default gateway.
type KubeVIPBGPPeerDefaultGateway struct{}

// KubeVIPBGPPeerASNFrom obtains the peer ASN dynamically.
type KubeVIPBGPPeerASNFrom struct {
	// IMDS obtains the peer ASN from the instance metadata service.
	IMDS KubeVIPBGPPeerIMDS `json:"imds"`
}

// KubeVIPBGPPeerIMDS reads the peer ASN from a metadata endpoint.
type KubeVIPBGPPeerIMDS struct {
	// URL is the metadata endpoint queried from each control plane host.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Format=uri
	URL string `json:"url"`
}

// KubeVIPGracefulWithdrawal controls deliberate VIP withdrawal before
// retirement.
type KubeVIPGracefulWithdrawal struct {
	// Disabled skips deliberate VIP withdrawal.
	// +optional
	// +kubebuilder:default=false
	Disabled *bool `json:"disabled,omitempty"`

	// FailurePolicy controls retirement after withdrawal fails or times out.
	// +optional
	// +kubebuilder:validation:Enum=Block;Continue
	// +kubebuilder:default=Block
	FailurePolicy string `json:"failurePolicy,omitempty"`

	// TimeoutSeconds limits the wait for VIP withdrawal. Zero waits without a
	// deadline.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:default=0
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`
}

// KubeVIPHealthCheck probes the local API server.
type KubeVIPHealthCheck struct {
	// FailureThreshold is the number of failed checks before withdrawing the
	// virtual IP advertisement.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=3
	FailureThreshold *int32 `json:"failureThreshold,omitempty"`

	// PeriodSeconds is the interval between health checks.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=5
	PeriodSeconds *int32 `json:"periodSeconds,omitempty"`

	// TimeoutSeconds limits an individual health check.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=10
	TimeoutSeconds *int32 `json:"timeoutSeconds,omitempty"`
}

// ---------------------------------------------------------------------------
// spec.machineTemplate.spec (readiness gates and taints)
// ---------------------------------------------------------------------------

// MachineReadinessGate names a Machine condition used as a readiness gate.
type MachineReadinessGate struct {
	// ConditionType refers to a condition with matching type in the Machine's
	// condition list.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=316
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*/)?(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])$`
	ConditionType string `json:"conditionType"`

	// Polarity of the conditionType. When omitted, the default is Positive.
	// +optional
	// +kubebuilder:validation:Enum=Positive;Negative
	Polarity string `json:"polarity,omitempty"`
}

// MachineTaint defines a taint equivalent to corev1.Taint, with a propagation
// field.
type MachineTaint struct {
	// Effect is the effect for the taint.
	// +kubebuilder:validation:Enum=NoSchedule;PreferNoSchedule;NoExecute
	Effect string `json:"effect"`

	// Key is the taint key to be applied to a node.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=317
	// +kubebuilder:validation:Pattern=`^([a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*\/)?([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9]$`
	Key string `json:"key"`

	// Propagation defines how this taint is propagated to nodes.
	// +kubebuilder:validation:Enum=Always;OnInitialization
	Propagation string `json:"propagation"`

	// Value is the taint value corresponding to the taint key.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?$`
	Value string `json:"value,omitempty"`
}

// ---------------------------------------------------------------------------
// spec.managementAccess
// ---------------------------------------------------------------------------

// ManagementAccess selects the authentication method in the generated
// kubeconfig Secret.
// +kubebuilder:validation:XValidation:rule="has(self.clientCertificate) != has(self.spiffeJWTPlugin)",message="select exactly one of clientCertificate and spiffeJWTPlugin"
type ManagementAccess struct {
	// ClientCertificate configures kubeconfig authentication with a client
	// certificate and private key.
	// +optional
	ClientCertificate *ManagementAccessClientCertificate `json:"clientCertificate,omitempty"`

	// SPIFFEJWTPlugin configures the SPIRE credential plugin.
	// +optional
	SPIFFEJWTPlugin *ManagementAccessSPIFFEJWTPlugin `json:"spiffeJWTPlugin,omitempty"`
}

// ManagementAccessClientCertificate selects client-certificate kubeconfig auth.
type ManagementAccessClientCertificate struct{}

// ManagementAccessSPIFFEJWTPlugin configures the SPIRE credential plugin.
type ManagementAccessSPIFFEJWTPlugin struct {
	// ExchangeEndpoint supplies SPIFFE_JWT_EXCHANGE_ENDPOINT.
	// +optional
	// +kubebuilder:validation:Format=uri
	ExchangeEndpoint string `json:"exchangeEndpoint,omitempty"`

	// Path is the plugin executable path in the environment using the
	// kubeconfig.
	// +kubebuilder:validation:MinLength=1
	Path string `json:"path"`

	// Socket is the Unix URI of the Workload API used by the plugin.
	// +kubebuilder:validation:Pattern=`^unix:///`
	Socket string `json:"socket"`
}

// ---------------------------------------------------------------------------
// spec.nodeAgent
// ---------------------------------------------------------------------------

// NodeAgent configures the provider's connection to each host agent.
// +kubebuilder:validation:XValidation:rule="!has(self.version) || has(self.update)",message="update is required when version is set"
type NodeAgent struct {
	// Authentication configures how the provider and node agent authenticate
	// each other.
	// +optional
	Authentication NodeAgentAuthentication `json:"authentication,omitempty,omitzero"`

	// Port is the TCP port on which the node agent listens.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`

	// SPIFFE declares the local identity domain and Workload API socket.
	SPIFFE NodeAgentSPIFFE `json:"spiffe"`

	// Update selects how to deliver node agent version updates.
	// +optional
	Update *NodeAgentUpdate `json:"update,omitempty"`

	// Version is an optional exact agent release.
	// +optional
	// +kubebuilder:validation:MinLength=1
	Version string `json:"version,omitempty"`
}

// NodeAgentAuthentication selects the agent authentication method.
// +kubebuilder:validation:XValidation:rule="!(has(self.spiffeMTLS) && has(self.tlsJWT))",message="spiffeMTLS and tlsJWT are mutually exclusive"
type NodeAgentAuthentication struct {
	// SPIFFEMTLS uses SPIFFE certificates for mutual TLS.
	// +optional
	SPIFFEMTLS *NodeAgentSPIFFEMTLS `json:"spiffeMTLS,omitempty"`

	// TLSJWT obtains a local JWT-SVID, exchanges it, and presents the resulting
	// identity token to the controller.
	// +optional
	TLSJWT *NodeAgentTLSJWT `json:"tlsJWT,omitempty"`
}

// NodeAgentSPIFFEMTLS selects SPIFFE mutual TLS.
type NodeAgentSPIFFEMTLS struct{}

// NodeAgentTLSJWT configures exchanged-JWT authentication.
type NodeAgentTLSJWT struct {
	// Algorithms lists the signature algorithms accepted when verifying the
	// node agent's exchanged JWT.
	// +listType=set
	// +kubebuilder:validation:MinItems=1
	Algorithms []string `json:"algorithms"`

	// ControllerIdentity selects how the agent authenticates the controller.
	ControllerIdentity NodeAgentControllerIdentity `json:"controllerIdentity"`

	// Issuer is the expected issuer of the exchanged identity token.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Format=uri
	Issuer string `json:"issuer"`

	// JWKSURI supplies the provider's verification keys for the exchanged token.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Format=uri
	JWKSURI string `json:"jwksURI"`

	// Subject identifies the node-agent workload.
	Subject NodeAgentTLSJWTSubject `json:"subject"`

	// TokenExchange configures the node's exchange request.
	TokenExchange NodeAgentTokenExchange `json:"tokenExchange"`
}

// NodeAgentControllerIdentity selects how the agent authenticates the
// controller.
// +kubebuilder:validation:XValidation:rule="has(self.spiffe) != has(self.externalCertificate)",message="select exactly one of spiffe or externalCertificate"
type NodeAgentControllerIdentity struct {
	// ExternalCertificate uses the client certificate and trust bundle from a
	// management-cluster Secret.
	// +optional
	ExternalCertificate *NodeAgentExternalCertificate `json:"externalCertificate,omitempty"`

	// SPIFFE uses the controller's X.509-SVID.
	// +optional
	SPIFFE *NodeAgentControllerSPIFFE `json:"spiffe,omitempty"`
}

// NodeAgentExternalCertificate references a client certificate Secret.
type NodeAgentExternalCertificate struct {
	// CertificateSecretRef identifies a Secret containing tls.crt, tls.key, and
	// ca.crt.
	CertificateSecretRef SecretObjectReference `json:"certificateSecretRef"`
}

// NodeAgentControllerSPIFFE selects the controller's X.509-SVID.
type NodeAgentControllerSPIFFE struct{}

// NodeAgentTLSJWTSubject identifies the node-agent workload.
type NodeAgentTLSJWTSubject struct {
	// Service is the service segment used by local workload registration.
	// +kubebuilder:validation:MinLength=1
	Service string `json:"service"`

	// Tenant is the tenant segment used by local workload registration.
	// +kubebuilder:validation:MinLength=1
	Tenant string `json:"tenant"`

	// TrustDomain is the expected domain of the exchanged JWT subject.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	TrustDomain string `json:"trustDomain"`
}

// NodeAgentTokenExchange configures the node's exchange request.
type NodeAgentTokenExchange struct {
	// CABundle supplies an optional trust bundle for the exchange endpoint.
	// +optional
	CABundle *NodeAgentCABundle `json:"caBundle,omitempty"`

	// URL receives the JWT-SVID and returns the identity token.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Format=uri
	URL string `json:"url"`
}

// NodeAgentCABundle references a trust bundle ConfigMap.
type NodeAgentCABundle struct {
	// ConfigMapKeyRef selects the public bundle to write on the host.
	ConfigMapKeyRef ConfigMapKeyReference `json:"configMapKeyRef"`
}

// NodeAgentSPIFFE declares the local identity domain and Workload API socket.
type NodeAgentSPIFFE struct {
	// TrustDomain is the domain in the node agent's SPIFFE identity.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	TrustDomain string `json:"trustDomain"`

	// WorkloadAPISocket is the Unix socket URI from which the node agent obtains
	// SPIFFE certificates or JWTs.
	// +kubebuilder:validation:Pattern=`^unix:///`
	WorkloadAPISocket string `json:"workloadAPISocket"`
}

// NodeAgentUpdate selects how to deliver node agent version updates.
// +kubebuilder:validation:XValidation:rule="has(self.apt) != has(self.bundle)",message="select exactly one of apt or bundle"
type NodeAgentUpdate struct {
	// APT uses the APT repositories already configured on the host.
	// +optional
	APT *NodeAgentUpdateAPT `json:"apt,omitempty"`

	// Bundle uses a configured server to download agent bundles.
	// +optional
	Bundle *NodeAgentUpdateBundle `json:"bundle,omitempty"`
}

// NodeAgentUpdateAPT selects APT-based updates.
type NodeAgentUpdateAPT struct{}

// NodeAgentUpdateBundle selects bundle-server updates.
type NodeAgentUpdateBundle struct {
	// ServerURL is the URL of the server that supplies agent update bundles.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Format=uri
	ServerURL string `json:"serverURL"`
}

// ---------------------------------------------------------------------------
// spec.spireAgent
// ---------------------------------------------------------------------------

// SpireAgent configures a SPIRE agent on every control plane host. Adding,
// changing, or removing this configuration replaces Machines.
type SpireAgent struct {
	// Attestation selects how this host proves its identity to SPIRE.
	Attestation SpireAgentAttestation `json:"attestation"`

	// DataDir is the SPIRE agent's local persistent-data directory.
	// +optional
	// +kubebuilder:validation:Pattern=`^/`
	DataDir string `json:"dataDir,omitempty"`

	// LogLevel sets the SPIRE agent's logging verbosity.
	// +optional
	LogLevel string `json:"logLevel,omitempty"`

	// Server is the SPIRE server connection used by the host agent.
	Server SpireAgentServer `json:"server"`

	// SocketPath is the absolute host path where SPIRE serves the Workload API.
	// +kubebuilder:validation:Pattern=`^/`
	SocketPath string `json:"socketPath"`

	// TrustBundle references the CA bundle used to authenticate the SPIRE
	// server.
	TrustBundle SpireAgentTrustBundle `json:"trustBundle"`

	// TrustDomain is the domain of identities issued by the SPIRE server.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	TrustDomain string `json:"trustDomain"`
}

// SpireAgentAttestation selects the host attestation method.
// +kubebuilder:validation:XValidation:rule="(has(self.joinToken) ? 1 : 0) + (has(self.tpm) ? 1 : 0) + (has(self.dsxImds) ? 1 : 0) == 1",message="select exactly one of joinToken, tpm, or dsxImds"
type SpireAgentAttestation struct {
	// DSXIMDS configures the host-image-provided metadata attestor plugin.
	// +optional
	DSXIMDS *SpireAttestationDSXIMDS `json:"dsxImds,omitempty"`

	// JoinToken creates a fresh per-Machine bootstrap token. Not for production.
	// +optional
	JoinToken *SpireAttestationJoinToken `json:"joinToken,omitempty"`

	// TPM configures the host-image-provided TPM attestor plugin.
	// +optional
	TPM *SpireAttestationTPM `json:"tpm,omitempty"`
}

// SpireAttestationDSXIMDS configures the metadata attestor plugin.
type SpireAttestationDSXIMDS struct {
	// Endpoint is the metadata service URL reached from the host.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Format=uri
	Endpoint string `json:"endpoint"`

	// PluginChecksum is the expected SHA-256 checksum of the plugin executable.
	// +kubebuilder:validation:Pattern=`^[a-fA-F0-9]{64}$`
	PluginChecksum string `json:"pluginChecksum"`

	// PluginPath is the absolute executable path provided by the image.
	// +kubebuilder:validation:Pattern=`^/`
	PluginPath string `json:"pluginPath"`
}

// SpireAttestationJoinToken configures join-token attestation.
type SpireAttestationJoinToken struct {
	// APIEndpoint optionally selects a distinct administrative endpoint.
	// +optional
	APIEndpoint string `json:"apiEndpoint,omitempty"`

	// TTL is the requested join-token lifetime, such as 10m or 1h.
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="join-token ttl must be a positive duration"
	TTL string `json:"ttl"`
}

// SpireAttestationTPM configures the TPM attestor plugin.
type SpireAttestationTPM struct {
	// PluginChecksum is the expected SHA-256 checksum of the plugin executable.
	// +kubebuilder:validation:Pattern=`^[a-fA-F0-9]{64}$`
	PluginChecksum string `json:"pluginChecksum"`

	// PluginPath is the absolute executable path provided by the image.
	// +kubebuilder:validation:Pattern=`^/`
	PluginPath string `json:"pluginPath"`
}

// SpireAgentServer is the SPIRE server connection used by the host agent.
type SpireAgentServer struct {
	// Address is the SPIRE server host name or address.
	// +kubebuilder:validation:MinLength=1
	Address string `json:"address"`

	// Port is the SPIRE server's listening port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	Port int32 `json:"port"`
}

// SpireAgentTrustBundle references the SPIRE server CA bundle.
type SpireAgentTrustBundle struct {
	// ConfigMapKeyRef selects the public bundle to write on the host.
	ConfigMapKeyRef ConfigMapKeyReference `json:"configMapKeyRef"`
}
