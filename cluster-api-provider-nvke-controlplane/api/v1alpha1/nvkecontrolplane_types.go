// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

// NVKEControlPlaneMachineTemplate describes the shape of the control-plane
// Machines the provider creates, one per replica.
type NVKEControlPlaneMachineTemplate struct {
	// ObjectMeta supplies labels and annotations for the created Machines and
	// infrastructure machines.
	// +optional
	ObjectMeta clusterv1.ObjectMeta `json:"metadata,omitempty,omitzero"`

	// Spec selects the infrastructure template and Machine lifecycle settings.
	Spec NVKEControlPlaneMachineTemplateSpec `json:"spec"`
}

// NVKEControlPlaneMachineTemplateSpec selects an infrastructure template and
// the Machine deletion settings.
type NVKEControlPlaneMachineTemplateSpec struct {
	// InfrastructureRef identifies the infrastructure provider's Machine
	// template in the control plane's namespace, as the Cluster API contract
	// reference (apiGroup + kind + name).
	InfrastructureRef clusterv1.ContractVersionedObjectReference `json:"infrastructureRef"`

	// Deletion configures the CAPI Machine controller's Node handling on
	// teardown. Standalone hosts skip Node-specific steps.
	// +optional
	Deletion NVKEControlPlaneMachineTemplateDeletion `json:"deletion,omitempty,omitzero"`

	// ReadinessGates adds Machine conditions that must be satisfied before a
	// Machine is ready. Supported only when kubelet.standalone is false.
	// +optional
	// +listType=map
	// +listMapKey=conditionType
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=32
	ReadinessGates []MachineReadinessGate `json:"readinessGates,omitempty"`

	// Taints are reconciled by core CAPI on registered Nodes.
	// +optional
	// +listType=map
	// +listMapKey=key
	// +listMapKey=effect
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=64
	Taints []MachineTaint `json:"taints,omitempty"`
}

// NVKEControlPlaneMachineTemplateDeletion configures Machine deletion timeouts.
// +kubebuilder:validation:MinProperties=1
type NVKEControlPlaneMachineTemplateDeletion struct {
	// NodeDrainTimeoutSeconds limits the total time spent draining the Node.
	// Zero means unlimited; omission uses the CAPI Machine default.
	// +optional
	// +kubebuilder:validation:Minimum=0
	NodeDrainTimeoutSeconds *int32 `json:"nodeDrainTimeoutSeconds,omitempty"`

	// NodeVolumeDetachTimeoutSeconds limits the wait for volumes to detach.
	// Zero means unlimited; omission uses the Machine default.
	// +optional
	// +kubebuilder:validation:Minimum=0
	NodeVolumeDetachTimeoutSeconds *int32 `json:"nodeVolumeDetachTimeoutSeconds,omitempty"`

	// NodeDeletionTimeoutSeconds limits attempts to delete the registered Node.
	// Zero means unlimited; omission uses the Machine default.
	// +optional
	// +kubebuilder:validation:Minimum=0
	NodeDeletionTimeoutSeconds *int32 `json:"nodeDeletionTimeoutSeconds,omitempty"`
}

// NVKEControlPlaneProvisioning bounds concurrent host preparation during
// creation and scale-up.
// +kubebuilder:validation:MinProperties=1
type NVKEControlPlaneProvisioning struct {
	// MaxInFlight caps how many new hosts are prepared in parallel.
	// +optional
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	MaxInFlight *int32 `json:"maxInFlight,omitempty"`
}

// NVKEControlPlaneRollingReplacement bounds a rolling replacement.
// +kubebuilder:validation:MinProperties=1
type NVKEControlPlaneRollingReplacement struct {
	// MaxSurge is zero or one and defaults to one. One prepares a replacement
	// before deleting an outdated Machine; zero deletes first.
	// +optional
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	// +kubebuilder:default=1
	MaxSurge *int32 `json:"maxSurge,omitempty"`
}

// NVKEControlPlaneUpdate bounds in-place and rolling updates.
// +kubebuilder:validation:MinProperties=1
type NVKEControlPlaneUpdate struct {
	// RollingReplacement bounds a rolling replacement.
	RollingReplacement NVKEControlPlaneRollingReplacement `json:"rollingReplacement"`
}

// NVKEControlPlaneLifecycle bounds how much of the control plane changes at
// once.
// +kubebuilder:validation:MinProperties=1
type NVKEControlPlaneLifecycle struct {
	// Provisioning bounds concurrent host preparation. When omitted, maxInFlight
	// defaults to 1 so create, scale-up, and rolling replacement serialize new hosts.
	// +optional
	// +kubebuilder:default={maxInFlight: 1}
	Provisioning NVKEControlPlaneProvisioning `json:"provisioning,omitempty,omitzero"`

	// Update bounds in-place and rolling updates.
	// +optional
	Update NVKEControlPlaneUpdate `json:"update,omitempty,omitzero"`
}

// NVKEControlPlaneSpec defines the desired state of an NVKEControlPlane.
// +kubebuilder:validation:XValidation:rule="((has(self.kubernetesConfig) && has(self.kubernetesConfig.etcd) && has(self.kubernetesConfig.etcd.local.partitions)) ? self.kubernetesConfig.etcd.local.partitions.transformMapEntry(i, p, {p.name: dyn(p.resources)}) : {}) == ((has(oldSelf.kubernetesConfig) && has(oldSelf.kubernetesConfig.etcd) && has(oldSelf.kubernetesConfig.etcd.local.partitions)) ? oldSelf.kubernetesConfig.etcd.local.partitions.transformMapEntry(i, p, {p.name: dyn(p.resources)}) : {})",message="partition names and resource mappings are creation-only"
// +kubebuilder:validation:XValidation:rule="!(has(self.machineTemplate.spec.readinessGates) && has(self.kubernetesConfig) && has(self.kubernetesConfig.kubelet) && has(self.kubernetesConfig.kubelet.standalone) && self.kubernetesConfig.kubelet.standalone)",message="readinessGates require kubelet.standalone to be false"
type NVKEControlPlaneSpec struct {
	// Replicas is the desired number of control-plane Machines. It must be a
	// positive odd count to preserve stacked-etcd quorum. Omission defaults to 1.
	// Zero is not supported.
	// +optional
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:XValidation:rule="self % 2 == 1",message="replicas must be an odd count"
	Replicas *int32 `json:"replicas,omitempty"`

	// Version is the desired Kubernetes release, such as v1.36.1 or 1.36.1.
	// +kubebuilder:validation:MaxLength=256
	// +kubebuilder:validation:Pattern=`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-((0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*))?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`
	// +kubebuilder:validation:XValidation:rule="semver(self, true).compareTo(semver('1.34.0')) >= 0",message="Kubernetes 1.34.0 or newer is required"
	Version string `json:"version"`

	// MachineTemplate describes the control-plane Machines to create.
	MachineTemplate NVKEControlPlaneMachineTemplate `json:"machineTemplate"`

	// Lifecycle bounds how much of the control plane changes at once.
	// +optional
	Lifecycle NVKEControlPlaneLifecycle `json:"lifecycle,omitempty,omitzero"`

	// ControlPlaneEndpoint reports the API server address. The provider fills
	// it in; omit it from the manifest.
	// +optional
	ControlPlaneEndpoint clusterv1.APIEndpoint `json:"controlPlaneEndpoint,omitempty,omitzero"`

	// LoadBalancer selects how clients reach the Kubernetes API server.
	LoadBalancer LoadBalancer `json:"loadBalancer"`

	// ManagementAccess selects the authentication method in the generated
	// kubeconfig Secret.
	ManagementAccess ManagementAccess `json:"managementAccess"`

	// Certificates configures control plane host certificates.
	// +optional
	Certificates NVKEControlPlaneCertificates `json:"certificates,omitempty,omitzero"`

	// HostCustomization writes files and runs commands before Kubernetes
	// bootstrap.
	// +optional
	HostCustomization HostCustomization `json:"hostCustomization,omitempty,omitzero"`

	// KubernetesConfig configures Kubernetes control plane components and
	// CoreDNS.
	// +optional
	// +kubebuilder:default={}
	KubernetesConfig KubernetesConfig `json:"kubernetesConfig,omitempty,omitzero"`

	// NodeAgent configures the provider's connection to each host agent.
	// +optional
	NodeAgent *NodeAgent `json:"nodeAgent,omitempty"`

	// SpireAgent configures a SPIRE agent on every control plane host.
	// +optional
	SpireAgent *SpireAgent `json:"spireAgent,omitempty"`
}

// NVKEControlPlaneInitializationStatus reports the initialization state the
// Cluster API control-plane contract requires.
// +kubebuilder:validation:MinProperties=1
type NVKEControlPlaneInitializationStatus struct {
	// ControlPlaneInitialized is true once the target API server is reachable.
	// +optional
	ControlPlaneInitialized *bool `json:"controlPlaneInitialized,omitempty"`
}

// NVKEControlPlaneStatus defines the observed state of an NVKEControlPlane.
type NVKEControlPlaneStatus struct {
	// Initialization reports the state the control-plane contract requires.
	// +optional
	Initialization NVKEControlPlaneInitializationStatus `json:"initialization,omitempty,omitzero"`

	// ExternalManagedControlPlane tells Cluster API whether the control plane
	// runs without registered Kubernetes Nodes. It is true in standalone mode
	// and false in registered mode.
	// +optional
	ExternalManagedControlPlane *bool `json:"externalManagedControlPlane,omitempty"`

	// Version is the Kubernetes version observed across the control-plane
	// Machines.
	// +optional
	Version *string `json:"version,omitempty"`

	// Replicas is the number of control-plane Machines the provider owns.
	// +optional
	// +kubebuilder:validation:Minimum=0
	Replicas *int32 `json:"replicas,omitempty"`

	// ReadyReplicas is the number of control-plane Machines that are ready.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ReadyReplicas *int32 `json:"readyReplicas,omitempty"`

	// AvailableReplicas is the number of control-plane Machines that are
	// available.
	// +optional
	// +kubebuilder:validation:Minimum=0
	AvailableReplicas *int32 `json:"availableReplicas,omitempty"`

	// UpToDateReplicas is the number of control-plane Machines that match the
	// desired spec.
	// +optional
	// +kubebuilder:validation:Minimum=0
	UpToDateReplicas *int32 `json:"upToDateReplicas,omitempty"`

	// Selector is the label selector in string form for the scale subresource.
	// +optional
	Selector string `json:"selector,omitempty"`

	// ObservedGeneration is the generation observed by the provider.
	// +optional
	// +kubebuilder:validation:Minimum=0
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions describes the current state of the control plane.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// NextCertRenewalDue is the next scheduled host-certificate renewal. A
	// value in the past is overdue unless a certificate-renewal operation is
	// currently in Operation.
	// +optional
	NextCertRenewalDue *metav1.Time `json:"nextCertRenewalDue,omitempty"`

	// Operation reports the in-flight, resumable progress of a multi-phase
	// control-plane operation such as etcd encryption, data-encryption-key
	// rotation, or certificate renewal. It is unset when no such operation is
	// running. The provider reads it to resume after a restart, stay fenced
	// after a failure, and serialize against conflicting spec changes; the
	// OperationInProgress condition surfaces the same state for gating and
	// visibility.
	// +optional
	Operation *NVKEControlPlaneOperation `json:"operation,omitempty"`
}

// NVKEControlPlaneOperationType identifies a long-running, multi-phase
// control-plane operation tracked on the NVKEControlPlane status.
type NVKEControlPlaneOperationType string

const (
	// OperationEtcdEncryption is one-way etcd encryption-at-rest enablement.
	OperationEtcdEncryption NVKEControlPlaneOperationType = "EtcdEncryption"
	// OperationEtcdKeyRotation is data-encryption-key rotation.
	OperationEtcdKeyRotation NVKEControlPlaneOperationType = "EtcdKeyRotation"
	// OperationCertificateRenewal is control-plane certificate renewal.
	OperationCertificateRenewal NVKEControlPlaneOperationType = "CertificateRenewal"
)

// ConditionOperationInProgress is the condition type the provider sets while a
// multi-phase control-plane operation is running or holds a retained failure
// fence. It gates every other reconcile step and surfaces the operation state.
const ConditionOperationInProgress = "OperationInProgress"

// NVKEControlPlaneOperation records the in-flight, resumable progress of a
// multi-phase control-plane operation. It carries no key material, ciphertext,
// or Secret references — only the non-secret checkpoint the reconcile loop
// needs to resume the operation, stay fenced after a failure, and serialize
// against conflicting changes.
type NVKEControlPlaneOperation struct {
	// Type is the operation currently in flight.
	// +kubebuilder:validation:Enum=EtcdEncryption;EtcdKeyRotation;CertificateRenewal
	Type NVKEControlPlaneOperationType `json:"type"`

	// Phase is the resumable phase within the operation's lifecycle, for example
	// "PromotePrimary" during key rotation. Phases are operation-specific.
	// +optional
	Phase string `json:"phase,omitempty"`

	// Owner identifies the execution that holds the operation, for example a
	// Temporal workflow or lease ID, so a later reconcile can tell whether an
	// in-flight operation is its own.
	// +optional
	Owner string `json:"owner,omitempty"`

	// StartedAt is when the operation began.
	// +optional
	StartedAt *metav1.Time `json:"startedAt,omitempty"`

	// Failed is true once the operation has failed and retains the control-plane
	// fence until an operator clears it.
	// +optional
	Failed bool `json:"failed,omitempty"`

	// RetiredNodes lists control-plane Machines an operator declared permanently
	// lost while a failed operation held the fence; only their removal may pass
	// the retained fence, so the operation can converge on the survivors.
	// +optional
	// +listType=set
	RetiredNodes []string `json:"retiredNodes,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:resource:path=nvkecontrolplanes,scope=Namespaced,categories=cluster-api,shortName=nvkecp
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
// +kubebuilder:metadata:labels=cluster.x-k8s.io/provider=control-plane-nvke
// +kubebuilder:metadata:labels=cluster.x-k8s.io/v1beta2=v1alpha1
// +kubebuilder:printcolumn:name="Initialized",type="boolean",JSONPath=".status.initialization.controlPlaneInitialized"
// +kubebuilder:printcolumn:name="Replicas",type="integer",JSONPath=".status.replicas"
// +kubebuilder:printcolumn:name="Version",type="string",JSONPath=".status.version"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// NVKEControlPlane is the Schema for the nvkecontrolplanes API.
type NVKEControlPlane struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   NVKEControlPlaneSpec   `json:"spec"`
	Status NVKEControlPlaneStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// NVKEControlPlaneList contains a list of NVKEControlPlane.
type NVKEControlPlaneList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []NVKEControlPlane `json:"items"`
}

func init() {
	objectTypes = append(objectTypes, &NVKEControlPlane{}, &NVKEControlPlaneList{})
}

// GetConditions returns the conditions of the control plane.
func (cp *NVKEControlPlane) GetConditions() []metav1.Condition {
	return cp.Status.Conditions
}

// SetConditions sets the conditions of the control plane.
func (cp *NVKEControlPlane) SetConditions(conditions []metav1.Condition) {
	cp.Status.Conditions = conditions
}

var (
	_ runtime.Object = &NVKEControlPlane{}
	_ runtime.Object = &NVKEControlPlaneList{}
)
