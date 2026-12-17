// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// BootstrapIdentityType selects the credential source for kubelet's first CSR.
// +kubebuilder:validation:Enum=SPIRE;DSXIMDS;External
type BootstrapIdentityType string

const (
	// BootstrapIdentityTypeSPIRE configures a SPIRE agent and SPIRE JWT exec plugin.
	BootstrapIdentityTypeSPIRE BootstrapIdentityType = "SPIRE"

	// BootstrapIdentityTypeDSXIMDS configures the DSX IMDS exec plugin directly.
	BootstrapIdentityTypeDSXIMDS BootstrapIdentityType = "DSXIMDS"

	// BootstrapIdentityTypeExternal uses an operator-supplied bootstrap kubeconfig path.
	BootstrapIdentityTypeExternal BootstrapIdentityType = "External"
)

// SPIRENodeAttestorType selects how the host SPIRE agent attests to the SPIRE server.
// +kubebuilder:validation:Enum=TPM;JoinToken
type SPIRENodeAttestorType string

const (
	// SPIRENodeAttestorTypeTPM uses the TPM node attestor plugin.
	SPIRENodeAttestorTypeTPM SPIRENodeAttestorType = "TPM"

	// SPIRENodeAttestorTypeJoinToken uses SPIRE's built-in join_token attestor.
	SPIRENodeAttestorTypeJoinToken SPIRENodeAttestorType = "JoinToken"
)

// SecretKeyRef identifies a key inside a Secret in the NVKEConfig's namespace.
type SecretKeyRef struct {
	// name is the Secret name in the NVKEConfig's namespace.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// key is the key within the Secret's data map.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Key string `json:"key"`
}

// BootstrapIdentity configures how kubelet authenticates when requesting its
// first client certificate.
// +kubebuilder:validation:XValidation:rule="self.type == 'SPIRE' ? has(self.spire) : !has(self.spire)",message="spire is required when type is SPIRE and forbidden otherwise"
// +kubebuilder:validation:XValidation:rule="self.type == 'DSXIMDS' || !has(self.dsxIMDS)",message="dsxIMDS is only allowed when type is DSXIMDS"
// +kubebuilder:validation:XValidation:rule="self.type == 'External' ? has(self.external) : !has(self.external)",message="external is required when type is External and forbidden otherwise"
type BootstrapIdentity struct {
	// type selects the credential source for kubelet's first CSR.
	// +required
	Type BootstrapIdentityType `json:"type"`

	// spire configures SPIRE-backed bootstrap identity. Used when type is SPIRE.
	// +optional
	SPIRE *SPIREBootstrapIdentity `json:"spire,omitempty"`

	// dsxIMDS configures direct DSX IMDS bootstrap identity. Used when type is DSXIMDS.
	// +optional
	DSXIMDS *DSXIMDSBootstrapIdentity `json:"dsxIMDS,omitempty"`

	// external configures an operator-supplied bootstrap kubeconfig. Used when type is External.
	// +optional
	External *ExternalBootstrapIdentity `json:"external,omitempty"`
}

// SPIREBootstrapIdentity configures the SPIRE agent and kubelet exec plugin on a worker.
type SPIREBootstrapIdentity struct {
	// agentConfigPath is the destination path for the generated SPIRE agent config file.
	// Defaults to the controller configuration (/etc/spire-agent/agent.conf).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	AgentConfigPath string `json:"agentConfigPath,omitempty"`

	// serverAddress is the SPIRE server host and port (host:port).
	// Defaults to the controller configuration.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	ServerAddress string `json:"serverAddress,omitempty"`

	// trustDomain is the SPIFFE trust domain.
	// Defaults to the controller configuration.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	TrustDomain string `json:"trustDomain,omitempty"`

	// trustBundleRef overrides the default SPIRE trust bundle with a Secret reference.
	// +optional
	TrustBundleRef *SecretKeyRef `json:"trustBundleRef,omitempty"`

	// trustBundlePath is the destination on the worker for the initial PEM trust bundle.
	// Defaults to the controller configuration (/etc/spire-agent/initial-trust-bundle.pem).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	TrustBundlePath string `json:"trustBundlePath,omitempty"`

	// nodeAttestor configures how the host SPIRE agent authenticates to the SPIRE server.
	// +required
	NodeAttestor SPIRENodeAttestor `json:"nodeAttestor"`

	// execPluginPath is the credential executable invoked by kubelet.
	// Defaults to the controller configuration (/opt/spiffe/bin/k8s-spiffe-workload-jwt-exec-auth).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	ExecPluginPath string `json:"execPluginPath,omitempty"`

	// workloadAPIEndpoint is the Workload API socket used by the exec plugin.
	// Defaults to the controller configuration (unix:///tmp/spire-agent/public/api.sock).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	WorkloadAPIEndpoint string `json:"workloadAPIEndpoint,omitempty"`

	// jwt configures the JWT-SVID requested by the exec plugin.
	// +optional
	JWT *SPIREJWTConfig `json:"jwt,omitempty"`
}

// SPIRENodeAttestor configures the SPIRE agent node attestor plugin.
// +kubebuilder:validation:XValidation:rule="self.type == 'JoinToken' || !has(self.joinToken)",message="joinToken is only allowed when type is JoinToken"
// +kubebuilder:validation:XValidation:rule="self.type != 'JoinToken' || !has(self.pluginCmd)",message="pluginCmd must be omitted when type is JoinToken"
type SPIRENodeAttestor struct {
	// type selects the node attestor: TPM or JoinToken.
	// +required
	Type SPIRENodeAttestorType `json:"type"`

	// pluginCmd overrides the external attestor plugin binary path.
	// Defaults to the controller configuration (/usr/local/lib/spire-agent/tpm_attestor_agent). Omit for JoinToken.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	PluginCmd string `json:"pluginCmd,omitempty"`

	// joinToken holds settings for the JoinToken node attestor.
	// +optional
	JoinToken *SPIREJoinTokenNodeAttestor `json:"joinToken,omitempty"`
}

// SPIREJoinTokenNodeAttestor configures the SPIRE join_token node attestor.
type SPIREJoinTokenNodeAttestor struct {
	// ttl overrides the per-Machine join token lifetime from the controller configuration.
	// +optional
	// +kubebuilder:validation:Type=string
	// +kubebuilder:validation:MaxLength=32
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s')",message="ttl must be a positive duration"
	TTL *metav1.Duration `json:"ttl,omitempty"`
}

// SPIREJWTConfig configures the JWT-SVID requested by kubelet's SPIRE exec plugin.
type SPIREJWTConfig struct {
	// audience overrides the JWT audience for the workload Kubernetes API.
	// Defaults to the CAPI Cluster name.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Audience string `json:"audience,omitempty"`

	// hint selects the bootstrap workload identity when multiple entries match.
	// Defaults to the controller configuration (kubelet-bootstrap).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Hint string `json:"hint,omitempty"`
}

// DSXIMDSBootstrapIdentity configures direct DSX IMDS exec authentication for kubelet.
type DSXIMDSBootstrapIdentity struct {
	// endpoint is the IMDS base URL used by the exec plugin.
	// Defaults to the controller configuration (http://169.254.169.254).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Endpoint string `json:"endpoint,omitempty"`

	// execPluginPath overrides the DSX IMDS exec plugin binary path.
	// Defaults to the controller configuration (/opt/dsx/bin/dsx-imds-credential).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	ExecPluginPath string `json:"execPluginPath,omitempty"`

	// audience overrides the audience for the workload Kubernetes API.
	// Defaults to the CAPI Cluster name.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=256
	Audience string `json:"audience,omitempty"`
}

// ExternalBootstrapIdentity configures an operator-supplied bootstrap kubeconfig path.
type ExternalBootstrapIdentity struct {
	// bootstrapKubeconfigPath is the required absolute path on the worker where
	// the join process reads the bootstrap kubeconfig.
	// +required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="self.startsWith('/')",message="bootstrapKubeconfigPath must be an absolute path"
	BootstrapKubeconfigPath string `json:"bootstrapKubeconfigPath"`
}

// NodeRegistrationOptions holds worker kubelet and Node registration overrides.
type NodeRegistrationOptions struct {
	// name sets the Node object name. Defaults to the owning Machine name.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name,omitempty"`

	// criSocket overrides the container runtime socket path.
	// Defaults to the controller configuration (unix:///var/run/containerd/containerd.sock).
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	CRISocket string `json:"criSocket,omitempty"`

	// kubeletExtraArgs passes extra command-line arguments to kubelet.
	// +optional
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	// +kubebuilder:validation:XValidation:rule="self.all(x, self.exists_one(y, x.name == y.name))",message="kubeletExtraArgs name must be unique"
	// +kubebuilder:validation:XValidation:rule="self.all(x, x.name.replace('_', '-') != 'hostname-override')",message="use nodeRegistration.name instead of hostname-override in kubeletExtraArgs"
	// +kubebuilder:validation:XValidation:rule="self.all(x, !(x.name.replace('_', '-') in ['bootstrap-kubeconfig', 'kubeconfig', 'config', 'config-dir']))",message="bootstrap-kubeconfig, kubeconfig, config, and config-dir are managed by the bootstrap provider and cannot be set in kubeletExtraArgs"
	KubeletExtraArgs []Arg `json:"kubeletExtraArgs,omitempty"`

	// disableAfterJoin controls whether bootstrap configures kubelet with registerNode: false
	// after join succeeds so a deleted node does not re-register on reboot.
	// Defaults to true.
	// +optional
	DisableAfterJoin *bool `json:"disableAfterJoin,omitempty"`
}

// NVKEConfigSpec defines the desired state of NVKEConfig for a worker Machine.
type NVKEConfigSpec struct {
	// bootstrapIdentity selects and configures how kubelet authenticates for TLS bootstrap.
	// +required
	BootstrapIdentity BootstrapIdentity `json:"bootstrapIdentity"`

	// files specifies extra files to write via cloud-init write_files.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=200
	// +kubebuilder:validation:XValidation:rule="self.all(x, (has(x.append) && x.append) || self.exists_one(y, (!has(y.append) || !y.append) && x.path == y.path))",message="duplicate non-append file paths are not allowed"
	Files []File `json:"files,omitempty"`

	// users specifies extra users to create via cloud-init.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	Users []User `json:"users,omitempty"`

	// diskSetup specifies partition tables and filesystems to configure via cloud-init.
	// +optional
	DiskSetup DiskSetup `json:"diskSetup,omitempty,omitzero"`

	// mounts specifies mount points to configure via cloud-init.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=100
	Mounts []MountPoints `json:"mounts,omitempty"`

	// ntp specifies NTP configuration for cloud-init.
	// +optional
	NTP NTP `json:"ntp,omitempty,omitzero"`

	// bootCommands specifies commands to run very early in boot via the cloud-init bootcmd module.
	// bootcmd runs on every boot; use cloud-init-per to run a bootcmd once, and put one-shot
	// join commands in preBootstrapCommands.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1000
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=10240
	BootCommands []string `json:"bootCommands,omitempty"`

	// preBootstrapCommands specifies commands to run before worker join in cloud-init runcmd.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1000
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=10240
	PreBootstrapCommands []string `json:"preBootstrapCommands,omitempty"`

	// postBootstrapCommands specifies commands to run after worker join succeeds in cloud-init runcmd.
	// +optional
	// +listType=atomic
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=1000
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=10240
	PostBootstrapCommands []string `json:"postBootstrapCommands,omitempty"`

	// nodeRegistration holds worker kubelet and Node registration overrides.
	// +optional
	NodeRegistration NodeRegistrationOptions `json:"nodeRegistration,omitempty,omitzero"`
}

// NVKEConfigStatus defines the observed state of NVKEConfig.
type NVKEConfigStatus struct {
	// conditions reports the current status of the NVKEConfig.
	// +optional
	// +listType=map
	// +listMapKey=type
	// +kubebuilder:validation:MaxItems=32
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// initialization provides observations of the bootstrap initialization process.
	// +optional
	Initialization NVKEConfigInitializationStatus `json:"initialization,omitempty,omitzero"`

	// dataSecretName is the name of the Secret storing the rendered cloud-init user data.
	// +optional
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	DataSecretName string `json:"dataSecretName,omitempty"`

	// observedGeneration is the latest generation observed by the controller.
	// +optional
	// +kubebuilder:validation:Minimum=1
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// NVKEConfigInitializationStatus reports bootstrap initialization state per the
// Cluster API v1beta2 bootstrap contract.
// +kubebuilder:validation:MinProperties=1
type NVKEConfigInitializationStatus struct {
	// dataSecretCreated is true once the bootstrap data Secret has been created.
	// +optional
	DataSecretCreated *bool `json:"dataSecretCreated,omitempty"`
}

// +kubebuilder:metadata:labels=cluster.x-k8s.io/provider=bootstrap-nvke
// +kubebuilder:metadata:labels=cluster.x-k8s.io/v1beta2=v1alpha1
// +kubebuilder:object:root=true
// +kubebuilder:resource:path=nvkeconfigs,scope=Namespaced,categories=cluster-api
// +kubebuilder:storageversion
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Cluster",type="string",JSONPath=".metadata.labels['cluster\\.x-k8s\\.io/cluster-name']",description="Cluster"
// +kubebuilder:printcolumn:name="Identity",type="string",JSONPath=".spec.bootstrapIdentity.type",description="Bootstrap identity type"
// +kubebuilder:printcolumn:name="Paused",type="string",JSONPath=`.status.conditions[?(@.type=="Paused")].status`,description="Reconciliation paused",priority=10
// +kubebuilder:printcolumn:name="Data secret created",type="string",JSONPath=".status.initialization.dataSecretCreated",description="Bootstrap data secret is created"
// +kubebuilder:printcolumn:name="Data secret name",type="string",JSONPath=".status.dataSecretName",description="Name of Secret containing bootstrap data",priority=10
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp",description="Time duration since creation of NVKEConfig"

// NVKEConfig is the Schema for the nvkeconfigs API.
type NVKEConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	// +required
	Spec NVKEConfigSpec `json:"spec,omitempty"`

	// +optional
	Status NVKEConfigStatus `json:"status,omitempty"`
}

// GetConditions returns the conditions of the NVKEConfig.
func (c *NVKEConfig) GetConditions() []metav1.Condition {
	return c.Status.Conditions
}

// SetConditions sets the conditions of the NVKEConfig.
func (c *NVKEConfig) SetConditions(conditions []metav1.Condition) {
	c.Status.Conditions = conditions
}

// +kubebuilder:object:root=true

// NVKEConfigList contains a list of NVKEConfig.
type NVKEConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NVKEConfig `json:"items"`
}

func init() {
	objectTypes = append(objectTypes, &NVKEConfig{}, &NVKEConfigList{})
}
