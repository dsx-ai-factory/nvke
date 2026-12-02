// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/dsx-ai-factory/nvke/cluster-api-provider-podvm/api/v1alpha1"
)

// The contract between the provider and the node image. The image side reads
// these names, so a change here is a change of the contract.
const (
	// nodeContainerName is the name of the one container of a pod.
	nodeContainerName = "node"

	// varDevicePath and etcdDevicePath are the block devices of the two
	// volumes. The entry point of the image makes a filesystem on an empty
	// device and mounts the first at /var and the second at /var/lib/etcd.
	varDevicePath  = "/dev/podvm-var"
	etcdDevicePath = "/dev/podvm-etcd"

	// bootstrapMountPath holds the bootstrap data as the file "value". The
	// image runs its commands one time for each machine, and writes a file
	// that is outside the /var volume again at each start.
	bootstrapMountPath = "/etc/podvm/bootstrap"
	bootstrapDataKey   = "value"

	machineNameEnv   = "PODVM_MACHINE_NAME"
	nodeAddressEnv   = "PODVM_NODE_ADDRESS"
	nodeInterfaceEnv = "PODVM_NODE_INTERFACE"

	// nodeInterface is the name that Multus gives to the first interface of
	// the network annotation.
	nodeInterface = "net1"

	// networksAnnotation is the pod annotation that Multus reads.
	networksAnnotation = "k8s.v1.cni.cncf.io/networks"

	// nodeAgentPort is the secure port of nvke-agent. The startup probe of
	// each pod connects to it, so the container counts as started when the
	// agent accepts a connection. The NVKE controller calls the agent as soon
	// as it knows the address of a machine, and each failed call costs it a
	// retry wait that grows to minutes. So the provider reports the address
	// only for a started container.
	//
	// The probe runs each 2 seconds and gives the node 20 minutes to come up:
	// 600 failures of 2 seconds each. After that the kubelet starts the
	// container again.
	nodeAgentPort           = 15005
	startupPeriodSeconds    = 2
	startupFailureThreshold = 600

	// endpointReadyCommand is the program of the node image that the readiness
	// probe of a control plane pod runs in the container. It passes when the
	// endpoint gate file of the node does not exist and /readyz of the local
	// API server answers within 2 seconds with a status code below 400. A
	// Service of the caller then sends traffic only to a pod whose API server
	// is ready and whose node is not withdrawn.
	//
	// The node agent closes the gate before an operation that restarts the
	// API server and opens it after the operation. The probe is the health
	// check of the shared Service, so the gate takes the node out of the
	// Service while the API server still answers. A call from the kubelet to
	// port 6443 cannot see the gate, so the probe runs a program in the guest.
	//
	// The probe runs each 2 seconds, waits 3 seconds for an answer, and takes
	// a pod out after 3 failures in a row. So a pod is out after about 6
	// seconds of failed answers, and after about 9 seconds when each probe
	// runs into its time limit. One slow answer does not take a pod out: with
	// a time limit of 1 second and one failure, a slow disk took all three
	// pods of a control plane out at one time, and the shared address refused
	// every call.
	endpointReadyCommand      = "/usr/local/bin/podvm-endpoint-ready"
	readinessPeriodSeconds    = 2
	readinessTimeoutSeconds   = 3
	readinessFailureThreshold = 3

	// podTerminationGracePeriodSeconds is the time a pod gets to stop before
	// the kubelet kills it. A control plane node was seen not to stop by
	// itself in the default of 30 seconds, so each pod that is deleted costs
	// the whole wait: a reboot request, a pod that ended, and each machine of
	// a cluster delete. 20 seconds keeps that wait short, and a longer time
	// only delays the new pod. The node keeps its state on the two volumes.
	podTerminationGracePeriodSeconds = 20

	varVolumeName       = "var"
	etcdVolumeName      = "etcd"
	bootstrapVolumeName = "bootstrap"
)

// networkSelection is one entry of the network annotation.
type networkSelection struct {
	Name      string   `json:"name"`
	Namespace string   `json:"namespace"`
	IPs       []string `json:"ips"`
	MAC       string   `json:"mac"`
}

func varClaimName(podName string) string        { return podName + "-var" }
func etcdClaimName(podName string) string       { return podName + "-etcd" }
func bootstrapSecretName(podName string) string { return podName + "-bootstrap" }

// ownedBy reports whether the provider made the object for this machine. The
// UID decides: a later PodVMMachine with the same name is another machine.
func ownedBy(obj client.Object, machine *infrav1.PodVMMachine) bool {
	return machine.UID != "" && obj.GetLabels()[infrav1.OwnerUIDLabel] == string(machine.UID)
}

// resourceConflict describes an object that has the name the provider needs
// and belongs to something else.
func resourceConflict(kind string, key client.ObjectKey) *machineProblem {
	return &machineProblem{
		reason:  infrav1.ResourceConflictReason,
		message: fmt.Sprintf("%s %s exists and does not belong to this PodVMMachine", kind, key),
	}
}

// createProblem says why a create call failed. A call that the API server
// rejected does not pass at the next try, and its cause is in the host
// cluster, so it goes into the Ready condition with the answer of the API
// server. Each other failure stays an error with a retry.
func createProblem(kind string, key client.ObjectKey, err error) error {
	if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
		return &machineProblem{
			reason:  infrav1.CreateRejectedReason,
			message: fmt.Sprintf("The API server rejected %s %s: %v", kind, key, err),
		}
	}
	return fmt.Errorf("failed to create %s %s: %w", kind, key, err)
}

// resourceLabels returns the labels of every object that the provider makes
// for a machine.
func resourceLabels(machine *infrav1.PodVMMachine, ownerMachine *clusterv1.Machine) map[string]string {
	return map[string]string{
		clusterv1.ClusterNameLabel:  ownerMachine.Spec.ClusterName,
		infrav1.MachineNameLabel:    ownerMachine.Name,
		infrav1.OwnerNamespaceLabel: machine.Namespace,
		infrav1.OwnerNameLabel:      machine.Name,
		infrav1.OwnerUIDLabel:       string(machine.UID),
	}
}

// podKey returns the place of the pod that the status of the machine records.
func podKey(machine *infrav1.PodVMMachine) client.ObjectKey {
	return client.ObjectKey{Namespace: machine.Status.PodNamespace, Name: machine.Status.PodName}
}

// ownedPod returns the pod of the machine, or nil when it does not exist. A
// pod with that name that belongs to something else is a problem.
func (r *MachineReconciler) ownedPod(ctx context.Context, machine *infrav1.PodVMMachine) (*corev1.Pod, error) {
	key := podKey(machine)
	pod := &corev1.Pod{}
	if err := r.client.Get(ctx, key, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get Pod %s: %w", key, err)
	}
	if !ownedBy(pod, machine) {
		return nil, resourceConflict("Pod", key)
	}
	return pod, nil
}

// nodeAgentAnswers reports whether the startup probe of the pod passed: the
// container "node" is started, so the node agent accepts connections.
func nodeAgentAnswers(pod *corev1.Pod) bool {
	for i := range pod.Status.ContainerStatuses {
		status := &pod.Status.ContainerStatuses[i]
		if status.Name == nodeContainerName {
			return ptr.Deref(status.Started, false)
		}
	}
	return false
}

// podUnschedulable reports whether the scheduler of the host cluster looked
// for a node for the pod and found none. It also returns the text of the
// scheduler.
//
// The scheduler writes the condition PodScheduled with the status False and
// the reason Unschedulable after an attempt that found no node. A pod that
// the scheduler has not looked at has no such condition. A pod with a node
// has it with the status True. Another reason, for example SchedulerError,
// is a failure of the scheduler and says nothing about room.
func podUnschedulable(pod *corev1.Pod) (string, bool) {
	for i := range pod.Status.Conditions {
		condition := &pod.Status.Conditions[i]
		if condition.Type == corev1.PodScheduled {
			return condition.Message,
				condition.Status == corev1.ConditionFalse && condition.Reason == corev1.PodReasonUnschedulable
		}
	}
	return "", false
}

// podFailureDomain returns the failure domain that a pod was built for, or ""
// for a pod with no required node rule.
//
// It reads the rule that podAffinity wrote. That rule always has one term with
// the host name label, and the one value of that term is the failure domain.
// Kubernetes does not let the node rule of a pod change, so the value is the
// failure domain in which the scheduler tries the pod. The provider keeps no
// second record of it. A second record could differ from the rule, and a pod
// of an earlier version of the provider would have none.
func podFailureDomain(pod *corev1.Pod) string {
	if pod.Spec.Affinity == nil || pod.Spec.Affinity.NodeAffinity == nil {
		return ""
	}
	required := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
	if required == nil {
		return ""
	}
	for i := range required.NodeSelectorTerms {
		for j := range required.NodeSelectorTerms[i].MatchExpressions {
			requirement := &required.NodeSelectorTerms[i].MatchExpressions[j]
			if requirement.Key == infrav1.HostNameLabelKey && requirement.Operator == corev1.NodeSelectorOpIn &&
				len(requirement.Values) == 1 {
				return requirement.Values[0]
			}
		}
	}
	return ""
}

// machineFailureDomain returns the failure domain for the pods of a machine:
// the record of where the machine was placed when it has one, and the failure
// domain that the owner Machine names before that. See recordFailureDomain.
func machineFailureDomain(machine *infrav1.PodVMMachine, ownerMachine *clusterv1.Machine) string {
	if machine.Status.FailureDomain != "" {
		return machine.Status.FailureDomain
	}
	return ownerMachine.Spec.FailureDomain
}

// podWaitsInAnotherFailureDomain reports whether the pod of a machine waits
// for a node with the node rule of another failure domain than the Machine
// names now. The provider then makes the pod again, see reconcilePod.
//
// A caller can move a Machine to another failure domain in place: it changes
// spec.failureDomain of the Machine and deletes nothing. Three things must be
// true for the pod to follow:
//
//   - The pod has no node. A pod that has a node stays where it is, also when
//     the Machine names another failure domain. Its virtual machine may run,
//     and its volumes can be on that host node.
//   - The machine is not provisioned. The volumes of a provisioned machine
//     hold the state of the node, and they can tie the node to its host node.
//   - The pod was built for another failure domain than the Machine names.
//     "No failure domain" is a value here too: a pod with no node rule
//     follows a Machine that now names a failure domain, and a pod with a
//     rule follows a Machine that now names none.
//
// The caller checks a fourth thing with a read of the API server: no volume
// claim of the machine is bound. See boundClaim.
//
// A machine with a record of its failure domain never follows the Machine.
// Its pods are built for the record, see machineFailureDomain.
func podWaitsInAnotherFailureDomain(pod *corev1.Pod, machine *infrav1.PodVMMachine, ownerMachine *clusterv1.Machine) bool {
	return pod.Spec.NodeName == "" &&
		!ptr.Deref(machine.Status.Initialization.Provisioned, false) &&
		podFailureDomain(pod) != machineFailureDomain(machine, ownerMachine)
}

// boundClaim returns the name of a volume claim of the machine that is bound
// to a volume, or "" when neither of the two is.
//
// A waiting pod follows the Machine to another failure domain only when no
// claim is bound. A volume can stay on one host node, and the node of the
// machine can then run only there. With binding at the first use the claims
// of a pod that never had a node are not bound.
//
// A claim counts as bound from the moment it names a volume. The provider
// keeps no cache of the claims, so this reads them from the API server.
func (r *MachineReconciler) boundClaim(ctx context.Context, machine *infrav1.PodVMMachine) (string, error) {
	for _, name := range []string{varClaimName(machine.Status.PodName), etcdClaimName(machine.Status.PodName)} {
		key := client.ObjectKey{Namespace: machine.Status.PodNamespace, Name: name}
		claim := &corev1.PersistentVolumeClaim{}
		if err := r.apiReader.Get(ctx, key, claim); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return "", fmt.Errorf("failed to get PersistentVolumeClaim %s: %w", key, err)
		}
		if claim.Spec.VolumeName != "" {
			return name, nil
		}
	}
	return "", nil
}

// boundClaimProblem returns what the Ready condition says about a pod that
// waits for a node and does not follow the Machine to another failure domain,
// because a volume claim of the machine is bound.
//
// The reason and the start of the message are the ones of the pod as it is,
// so a report still names only the failure domain of the pod. The end of the
// message says why the pod stays. It names the failure domain of the Machine
// with no "failure domain" in front of it, so that no caller reads it as a
// report about that failure domain.
func boundClaimProblem(pod *corev1.Pod, claim, namedByMachine string) *machineProblem {
	problem := unschedulableProblem(pod)
	if problem == nil {
		problem = &machineProblem{
			reason:  infrav1.WaitingForPodReason,
			message: fmt.Sprintf("Pod %s/%s does not run yet", pod.Namespace, pod.Name),
		}
	}
	problem.message = fmt.Sprintf(
		"%s. The volume claim %s of the machine is bound, so the pod stays in the failure domain %q and does not follow the Machine to %q",
		strings.TrimSuffix(problem.message, "."), claim, podFailureDomain(pod), namedByMachine)
	return problem
}

// unschedulableProblem returns what the Ready condition says about a pod that
// the scheduler cannot place, or nil for a pod that has a node or that the
// scheduler has not looked at.
//
// The failure domain of the Machine is a required node rule of the pod. So
// when the pod has that rule, a pod with no node means that this failure
// domain has no room for the machine, and the reason says so. The NVKE
// controller reads that reason and can place the node in another failure
// domain. With no failure domain every node of the host cluster was a
// candidate, and the reason is the general one.
//
// The name of the failure domain comes from the pod and not from the Machine.
// A caller can give the Machine another failure domain while the pod still
// has the rule of the first one. The scheduler never tried the pod in the new
// failure domain, so a report that names it would be false, and the caller
// would move the node again for no reason.
//
// The message of the reason FailureDomainUnavailable starts with
// failure domain "<name>": and that start is a contract. A caller that moves
// a Machine to another failure domain matches it with the failure domain that
// the Machine names, in the same form for each provider.
func unschedulableProblem(pod *corev1.Pod) *machineProblem {
	schedulerText, unschedulable := podUnschedulable(pod)
	if !unschedulable {
		return nil
	}
	if schedulerText == "" {
		schedulerText = "the scheduler gave no message"
	}

	if failureDomain := podFailureDomain(pod); failureDomain != "" {
		return &machineProblem{
			reason: infrav1.FailureDomainUnavailableReason,
			message: fmt.Sprintf("failure domain %q: Pod %s/%s cannot be scheduled: %s",
				failureDomain, pod.Namespace, pod.Name, schedulerText),
		}
	}
	return &machineProblem{
		reason:  infrav1.PodUnschedulableReason,
		message: fmt.Sprintf("Pod %s/%s cannot be scheduled: %s", pod.Namespace, pod.Name, schedulerText),
	}
}

// deletePod deletes exactly the pod that the caller saw. The UID guards
// against a pod with the same name that was made in the meantime.
func (r *MachineReconciler) deletePod(ctx context.Context, pod *corev1.Pod) error {
	err := r.client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID})
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return fmt.Errorf("failed to delete Pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	return nil
}

// deletePodWithNoNode deletes a pod only in the state in which the caller saw
// it, and reports whether the pod is on its way out or gone.
//
// The caller saw a pod with no node. The resource version in the call keeps
// the rule that a pod with a node stays: when the scheduler placed the pod
// after the read, the API server refuses the delete. The cache of the
// provider can lag behind such a change. A refused delete is no error, and
// the bool is false.
func (r *MachineReconciler) deletePodWithNoNode(ctx context.Context, pod *corev1.Pod) (bool, error) {
	err := r.client.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion})
	switch {
	case err == nil, apierrors.IsNotFound(err):
		return true, nil
	case apierrors.IsConflict(err):
		return false, nil
	}
	return false, fmt.Errorf("failed to delete Pod %s/%s: %w", pod.Namespace, pod.Name, err)
}

// createPodResources makes what a pod needs and then the pod: the copy of the
// bootstrap Secret, the two volume claims, the record of the claims, the pod.
// Each step leaves an object that exists as it is, so the pod of a lost pod
// gets the claims and the Secret of the pod before it.
//
// The record of the claims is in the API server before the first pod exists.
// A guest can write to a claim only from the start of a pod that mounts it, so
// the record is there before any state of the node is. A write of the record
// that fails ends the run, and no pod is made. That holds also for a write
// that the API server accepts and does not keep, see recordVolumeClaims.
//
// The provider makes the claims only for a machine whose claims cannot hold
// state yet. For each other machine it makes no claim. It checks the two
// claims before it makes anything, and a lost claim ends the run. See
// requireClaims.
func (r *MachineReconciler) createPodResources(
	ctx context.Context,
	machine *infrav1.PodVMMachine,
	ownerMachine *clusterv1.Machine,
	infraCluster *infrav1.PodVMCluster,
	logger *slog.Logger,
) error {
	labels := resourceLabels(machine, ownerMachine)

	recorded, err := r.claimRecordOf(ctx, machine)
	if err != nil {
		return err
	}

	canHoldState := claimsCanHoldState(recorded)
	if canHoldState {
		if err := r.requireClaims(ctx, machine, recorded.Status.VolumeClaims); err != nil {
			return err
		}
	}
	if err := r.ensureBootstrapSecret(ctx, machine, ownerMachine, labels, logger); err != nil {
		return err
	}
	if !canHoldState {
		varClaim, etcdClaim, err := r.ensureClaims(ctx, machine, labels, logger)
		if err != nil {
			return err
		}
		if err := r.recordVolumeClaims(ctx, machine, varClaim.UID, etcdClaim.UID, logger); err != nil {
			return err
		}
	}

	pod, err := buildPod(machine, ownerMachine, infraCluster, labels)
	if err != nil {
		return err
	}
	if err := r.client.Create(ctx, pod); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return createProblem("Pod", client.ObjectKeyFromObject(pod), err)
		}
		// The cache did not show a pod that exists. It is either the pod this
		// provider made a moment ago, or a pod of something else.
		existing := &corev1.Pod{}
		key := client.ObjectKeyFromObject(pod)
		if err := r.apiReader.Get(ctx, key, existing); err != nil {
			return fmt.Errorf("failed to get Pod %s: %w", key, err)
		}
		if !ownedBy(existing, machine) {
			return resourceConflict("Pod", key)
		}
		return nil
	}

	logger.Info("Made the pod of the machine",
		"pod", pod.Name, "podNamespace", pod.Namespace, "address", machine.Status.Address,
		"failureDomain", machineFailureDomain(machine, ownerMachine),
	)
	return nil
}

// ensureBootstrapSecret copies the bootstrap data of the owner Machine into
// the pod namespace, where the pod can mount it.
//
// It copies one time. A copy that exists stays as it is: the node applied the
// data at its first start, the join token in it worked one time, and the NVKE
// controller deletes the source when it deletes the Machine.
func (r *MachineReconciler) ensureBootstrapSecret(
	ctx context.Context,
	machine *infrav1.PodVMMachine,
	ownerMachine *clusterv1.Machine,
	labels map[string]string,
	logger *slog.Logger,
) error {
	key := client.ObjectKey{Namespace: machine.Status.PodNamespace, Name: bootstrapSecretName(machine.Status.PodName)}
	existing := &corev1.Secret{}
	err := r.apiReader.Get(ctx, key, existing)
	if err == nil {
		if !ownedBy(existing, machine) {
			return resourceConflict("Secret", key)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to get Secret %s: %w", key, err)
	}

	sourceKey := client.ObjectKey{
		Namespace: ownerMachine.Namespace,
		Name:      ptr.Deref(ownerMachine.Spec.Bootstrap.DataSecretName, ""),
	}
	if sourceKey.Name == "" {
		return &machineProblem{
			reason:  infrav1.WaitingForBootstrapDataReason,
			message: "Waiting for spec.bootstrap.dataSecretName of the owner Machine",
		}
	}
	source := &corev1.Secret{}
	if err := r.apiReader.Get(ctx, sourceKey, source); err != nil {
		if apierrors.IsNotFound(err) {
			return &machineProblem{
				reason:  infrav1.BootstrapDataNotFoundReason,
				message: fmt.Sprintf("Bootstrap data Secret %s does not exist, and the pod namespace holds no copy", sourceKey),
			}
		}
		return fmt.Errorf("failed to get the bootstrap data Secret %s: %w", sourceKey, err)
	}
	value := source.Data[bootstrapDataKey]
	if len(value) == 0 {
		return &machineProblem{
			reason:  infrav1.BootstrapDataNotFoundReason,
			message: fmt.Sprintf("Bootstrap data Secret %s has no %q data", sourceKey, bootstrapDataKey),
		}
	}

	secretCopy := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name, Labels: labels},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{bootstrapDataKey: value},
	}
	if err := r.client.Create(ctx, secretCopy); err != nil {
		// Also for "already exists": the next reconcile reads the object and
		// checks whose it is before a pod mounts it.
		return createProblem("Secret", key, err)
	}
	logger.Info("Copied the bootstrap data into the pod namespace", "secret", key.Name, "podNamespace", key.Namespace)
	return nil
}

// ensureClaims makes the two volume claims of a machine when they do not
// exist. It returns the claim of /var and the claim of etcd.
func (r *MachineReconciler) ensureClaims(
	ctx context.Context,
	machine *infrav1.PodVMMachine,
	labels map[string]string,
	logger *slog.Logger,
) (*corev1.PersistentVolumeClaim, *corev1.PersistentVolumeClaim, error) {
	varClaim, err := r.ensureClaim(ctx, machine,
		buildClaim(machine, varClaimName(machine.Status.PodName), machine.Spec.Volumes.Var, labels), logger)
	if err != nil {
		return nil, nil, err
	}
	etcdClaim, err := r.ensureClaim(ctx, machine,
		buildClaim(machine, etcdClaimName(machine.Status.PodName), machine.Spec.Volumes.Etcd, labels), logger)
	if err != nil {
		return nil, nil, err
	}
	return varClaim, etcdClaim, nil
}

// ensureClaim makes one volume claim when it does not exist, and returns the
// claim as the API server holds it. A claim that exists stays as it is: it
// holds the state of the node.
func (r *MachineReconciler) ensureClaim(
	ctx context.Context,
	machine *infrav1.PodVMMachine,
	claim *corev1.PersistentVolumeClaim,
	logger *slog.Logger,
) (*corev1.PersistentVolumeClaim, error) {
	key := client.ObjectKeyFromObject(claim)
	existing := &corev1.PersistentVolumeClaim{}
	err := r.apiReader.Get(ctx, key, existing)
	if err == nil {
		if !ownedBy(existing, machine) {
			return nil, resourceConflict("PersistentVolumeClaim", key)
		}
		return existing, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("failed to get PersistentVolumeClaim %s: %w", key, err)
	}

	if err := r.client.Create(ctx, claim); err != nil {
		return nil, createProblem("PersistentVolumeClaim", key, err)
	}
	logger.Info("Made a volume claim", "claim", key.Name, "podNamespace", key.Namespace)
	return claim, nil
}

// requireClaims checks the two volume claims of a machine whose claims can
// hold the state of a node, and makes none. A claim is lost when it is gone,
// when it is not the recorded claim, when it is being deleted, or when it lost
// its volume. An empty claim in its place would start the node with no state
// under the identity of the machine. For etcd that is a member that comes
// back with no data. So the provider reports the loss in the Ready condition,
// and the caller makes no pod.
//
// The provider cannot see whether a guest wrote to a claim. So each claim of
// a machine with the record counts, also when its first pod never ran.
//
// The record is nil for a provisioned machine that was made before the
// provider kept the record. Its claims are known by their owner labels then.
func (r *MachineReconciler) requireClaims(
	ctx context.Context,
	machine *infrav1.PodVMMachine,
	record *infrav1.PodVMVolumeClaimsStatus,
) error {
	claims := []struct {
		name     string
		recorded types.UID
	}{
		{name: varClaimName(machine.Status.PodName)},
		{name: etcdClaimName(machine.Status.PodName)},
	}
	if record != nil {
		claims[0].recorded, claims[1].recorded = record.VarUID, record.EtcdUID
	}

	var lost []string
	for _, entry := range claims {
		key := client.ObjectKey{Namespace: machine.Status.PodNamespace, Name: entry.name}
		claim := &corev1.PersistentVolumeClaim{}
		err := r.apiReader.Get(ctx, key, claim)
		switch {
		case apierrors.IsNotFound(err):
			lost = append(lost, fmt.Sprintf("PersistentVolumeClaim %s is gone", key))
		case err != nil:
			return fmt.Errorf("failed to get PersistentVolumeClaim %s: %w", key, err)
		case record != nil && claim.UID != entry.recorded:
			lost = append(lost, fmt.Sprintf(
				"PersistentVolumeClaim %s is not the claim of this machine: it has the UID %s, and the record of the machine has %s",
				key, claim.UID, entry.recorded))
		case record == nil && !ownedBy(claim, machine):
			return resourceConflict("PersistentVolumeClaim", key)
		case !claim.DeletionTimestamp.IsZero():
			lost = append(lost, fmt.Sprintf("PersistentVolumeClaim %s is being deleted", key))
		case claim.Status.Phase == corev1.ClaimLost:
			lost = append(lost, fmt.Sprintf("PersistentVolumeClaim %s lost its volume", key))
		}
	}
	if len(lost) == 0 {
		return nil
	}
	return &machineProblem{
		reason: infrav1.VolumeClaimLostReason,
		message: fmt.Sprintf("%s. The volume claims of a machine hold the state of its node, "+
			"so the provider makes no empty claim and no pod. Replace the node", strings.Join(lost, ", and ")),
	}
}

// claimsCanHoldState reports whether a guest of the machine can have written
// to its volume claims. That is so for a machine with the record of its
// claims, which the provider writes before it makes the first pod. It is also
// so for a provisioned machine. A provisioned machine with no record was made
// before the provider kept the record.
func claimsCanHoldState(machine *infrav1.PodVMMachine) bool {
	return machine.Status.VolumeClaims != nil || ptr.Deref(machine.Status.Initialization.Provisioned, false)
}

// claimRecordOf returns the machine to read the record of the volume claims
// and the provisioned flag from. The provider writes each of them one time
// and never takes it back, so a cached machine that has the record is enough.
// A cached machine with no record proves nothing, because the cache can lag
// behind the write. The API server answers then.
//
// It returns errMachineGone when the API server no longer has the machine.
func (r *MachineReconciler) claimRecordOf(ctx context.Context, machine *infrav1.PodVMMachine) (*infrav1.PodVMMachine, error) {
	if machine.Status.VolumeClaims != nil {
		return machine, nil
	}
	return r.machineFromAPIServer(ctx, machine)
}

// machineFromAPIServer reads the machine directly from the API server. It
// returns errMachineGone when the API server no longer has the machine.
func (r *MachineReconciler) machineFromAPIServer(ctx context.Context, machine *infrav1.PodVMMachine) (*infrav1.PodVMMachine, error) {
	current := &infrav1.PodVMMachine{}
	if err := r.apiReader.Get(ctx, client.ObjectKeyFromObject(machine), current); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errMachineGone
		}
		return nil, fmt.Errorf("failed to read the volume claim record of PodVMMachine %s: %w", machine.Name, err)
	}
	if current.UID != machine.UID {
		// A later machine has the name. The machine of this run is gone.
		return nil, errMachineGone
	}
	return current, nil
}

// recordVolumeClaims writes the record of the two volume claims of a machine:
// the UID of each. A later claim with the same name has another UID.
//
// It then reads the machine from the API server and checks that the record is
// there. An API server with a PodVMMachine CRD that is older than the provider
// accepts the write, drops the field that its CRD does not have, and reports
// no error. The machine would then have a pod and no record. So a record that
// the API server did not keep is a problem with the reason CRDOutdated, and
// the caller makes no pod.
func (r *MachineReconciler) recordVolumeClaims(
	ctx context.Context,
	machine *infrav1.PodVMMachine,
	varUID, etcdUID types.UID,
	logger *slog.Logger,
) error {
	record := infrav1.PodVMVolumeClaimsStatus{VarUID: varUID, EtcdUID: etcdUID}
	before := machine.DeepCopy()
	machine.Status.VolumeClaims = record.DeepCopy()
	if err := r.patchStatus(ctx, machine, before); err != nil {
		return err
	}

	stored, err := r.machineFromAPIServer(ctx, machine)
	if err != nil {
		return err
	}
	if stored.Status.VolumeClaims == nil || *stored.Status.VolumeClaims != record {
		// The machine of this run must not show a record that the API server
		// does not have.
		machine.Status.VolumeClaims = nil
		return &machineProblem{
			reason: infrav1.CRDOutdatedReason,
			message: "The API server did not keep status.volumeClaims of this PodVMMachine: the PodVMMachine CRD of the host " +
				"cluster does not have the field. The provider makes no pod for a machine with no record of its volume claims. " +
				"Apply the manifests of the provider again",
		}
	}
	logger.Info("Recorded the volume claims of the machine", "varUID", varUID, "etcdUID", etcdUID)
	return nil
}

// recordClaimsOfPod writes the record of the volume claims for a machine that
// has a pod and no record: a machine that was made before the provider kept
// the record. The pod mounts the two claims of the machine. The record is
// written when both exist and carry the owner labels of the machine. Until
// then the machine has no record, and its provisioned flag stands in for it,
// see claimsCanHoldState.
//
// A record that the API server does not keep is no reason to stop here. The
// pod of the machine exists, and the rest of the run reports it. The log has
// a warning for each such run.
func (r *MachineReconciler) recordClaimsOfPod(
	ctx context.Context,
	machine *infrav1.PodVMMachine,
	pod *corev1.Pod,
	logger *slog.Logger,
) error {
	if pod == nil || machine.Status.VolumeClaims != nil {
		return nil
	}
	recorded, err := r.claimRecordOf(ctx, machine)
	if err != nil {
		return err
	}
	if recorded.Status.VolumeClaims != nil {
		// The cache does not show the record yet.
		return nil
	}

	uids := make([]types.UID, 0, 2)
	for _, name := range []string{varClaimName(machine.Status.PodName), etcdClaimName(machine.Status.PodName)} {
		key := client.ObjectKey{Namespace: machine.Status.PodNamespace, Name: name}
		claim := &corev1.PersistentVolumeClaim{}
		if err := r.apiReader.Get(ctx, key, claim); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return fmt.Errorf("failed to get PersistentVolumeClaim %s: %w", key, err)
		}
		if !ownedBy(claim, machine) {
			return nil
		}
		uids = append(uids, claim.UID)
	}

	err = r.recordVolumeClaims(ctx, machine, uids[0], uids[1], logger)
	var problem *machineProblem
	if errors.As(err, &problem) && problem.reason == infrav1.CRDOutdatedReason {
		logger.Warn("Machine has a pod and no record of its volume claims", "reason", problem.reason, "message", problem.message)
		return nil
	}
	return err
}

// deleteMachineResources deletes the pod, the two volume claims and the copy
// of the bootstrap Secret of a machine. It returns the objects that still
// exist, so the caller can wait for them.
//
// It reads each object directly from the API server: "gone" must be true at
// this moment, not in a cache. An object that the provider did not make for
// this machine stays, and does not hold the delete.
func (r *MachineReconciler) deleteMachineResources(
	ctx context.Context,
	machine *infrav1.PodVMMachine,
	logger *slog.Logger,
) ([]string, error) {
	namespace, podName := machine.Status.PodNamespace, machine.Status.PodName
	objects := []struct {
		kind   string
		object client.Object
		name   string
	}{
		{kind: "Pod", object: &corev1.Pod{}, name: podName},
		{kind: "PersistentVolumeClaim", object: &corev1.PersistentVolumeClaim{}, name: varClaimName(podName)},
		{kind: "PersistentVolumeClaim", object: &corev1.PersistentVolumeClaim{}, name: etcdClaimName(podName)},
		{kind: "Secret", object: &corev1.Secret{}, name: bootstrapSecretName(podName)},
	}

	var remaining []string
	for _, entry := range objects {
		key := client.ObjectKey{Namespace: namespace, Name: entry.name}
		if err := r.apiReader.Get(ctx, key, entry.object); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return nil, fmt.Errorf("failed to get %s %s: %w", entry.kind, key, err)
		}
		if !ownedBy(entry.object, machine) {
			logger.Warn("Leaving an object that does not belong to this machine", "kind", entry.kind, "name", key.Name)
			continue
		}

		remaining = append(remaining, entry.kind+"/"+entry.name)
		if !entry.object.GetDeletionTimestamp().IsZero() {
			continue
		}
		uid := entry.object.GetUID()
		err := r.client.Delete(ctx, entry.object, client.Preconditions{UID: &uid})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return nil, fmt.Errorf("failed to delete %s %s: %w", entry.kind, key, err)
		}
		logger.Info("Deleted an object of the machine", "kind", entry.kind, "name", key.Name)
	}
	return remaining, nil
}

// buildClaim builds one volume claim with the volume mode Block. The node
// image makes the filesystem, so the provider never asks for one.
func buildClaim(
	machine *infrav1.PodVMMachine,
	name string,
	volume infrav1.PodVMVolume,
	labels map[string]string,
) *corev1.PersistentVolumeClaim {
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: machine.Status.PodNamespace, Name: name, Labels: labels},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			VolumeMode:  ptr.To(corev1.PersistentVolumeBlock),
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: volume.Size.DeepCopy()},
			},
		},
	}
	if volume.StorageClassName != "" {
		claim.Spec.StorageClassName = ptr.To(volume.StorageClassName)
	}
	return claim
}

// buildPod builds the pod of a machine. Everything in it is a function of the
// machine, its owner and the cluster, so a new pod for the same machine is the
// same pod: same name, same claims, same address, same hardware address. Its
// node rule follows the failure domain that the owner Machine names at that
// time, until the machine has a place. From then on it is the rule of the
// recorded failure domain, see machineFailureDomain.
func buildPod(
	machine *infrav1.PodVMMachine,
	ownerMachine *clusterv1.Machine,
	infraCluster *infrav1.PodVMCluster,
	labels map[string]string,
) (*corev1.Pod, error) {
	podName := machine.Status.PodName
	nodeAddress := fmt.Sprintf("%s/%d", machine.Status.Address, infraCluster.Spec.AddressRange.PrefixLength)

	networks, err := json.Marshal([]networkSelection{{
		Name:      infraCluster.Spec.NetworkAttachment.Name,
		Namespace: infraCluster.NetworkAttachmentNamespace(),
		IPs:       []string{nodeAddress},
		MAC:       machine.Status.HardwareAddress,
	}})
	if err != nil {
		return nil, fmt.Errorf("failed to encode the network annotation of Pod %s: %w", podName, err)
	}

	podLabels := make(map[string]string, len(labels)+1)
	for key, value := range labels {
		podLabels[key] = value
	}
	controlPlaneValue, isControlPlane := ownerMachine.Labels[clusterv1.MachineControlPlaneLabel]
	if isControlPlane {
		podLabels[clusterv1.MachineControlPlaneLabel] = controlPlaneValue
	}

	container := corev1.Container{
		Name:            nodeContainerName,
		Image:           machine.Spec.Image,
		ImagePullPolicy: machine.Spec.ImagePullPolicy,
		SecurityContext: &corev1.SecurityContext{Privileged: ptr.To(true)},
		Env: []corev1.EnvVar{
			{Name: machineNameEnv, Value: ownerMachine.Name},
			{Name: nodeAddressEnv, Value: nodeAddress},
			{Name: nodeInterfaceEnv, Value: nodeInterface},
		},
		// Requests are equal to limits. The Kata runtime sizes the virtual
		// machine from the limits.
		Resources: corev1.ResourceRequirements{
			Limits:   machineResourceList(machine.Spec.Resources),
			Requests: machineResourceList(machine.Spec.Resources),
		},
		VolumeDevices: []corev1.VolumeDevice{
			{Name: varVolumeName, DevicePath: varDevicePath},
			{Name: etcdVolumeName, DevicePath: etcdDevicePath},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: bootstrapVolumeName, MountPath: bootstrapMountPath, ReadOnly: true},
		},
		// For each machine, control plane or not: the node agent runs on
		// every node.
		StartupProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{
				Port: intstr.FromInt32(nodeAgentPort),
			}},
			PeriodSeconds:    startupPeriodSeconds,
			FailureThreshold: startupFailureThreshold,
		},
	}
	if isControlPlane {
		container.ReadinessProbe = &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{
				Command: []string{endpointReadyCommand},
			}},
			PeriodSeconds:    readinessPeriodSeconds,
			TimeoutSeconds:   readinessTimeoutSeconds,
			FailureThreshold: readinessFailureThreshold,
		}
	}

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   machine.Status.PodNamespace,
			Name:        podName,
			Labels:      podLabels,
			Annotations: map[string]string{networksAnnotation: string(networks)},
		},
		Spec: corev1.PodSpec{
			RuntimeClassName: ptr.To(infraCluster.Spec.RuntimeClassName),
			// The node needs no token of the host cluster and no Service
			// variables of the pod namespace.
			AutomountServiceAccountToken:  ptr.To(false),
			EnableServiceLinks:            ptr.To(false),
			RestartPolicy:                 corev1.RestartPolicyAlways,
			TerminationGracePeriodSeconds: ptr.To(int64(podTerminationGracePeriodSeconds)),
			Affinity:                      podAffinity(machine, ownerMachine, infraCluster),
			Containers:                    []corev1.Container{container},
			Volumes: []corev1.Volume{
				{Name: varVolumeName, VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: varClaimName(podName)},
				}},
				{Name: etcdVolumeName, VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: etcdClaimName(podName)},
				}},
				{Name: bootstrapVolumeName, VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: bootstrapSecretName(podName),
						Items:      []corev1.KeyToPath{{Key: bootstrapDataKey, Path: bootstrapDataKey}},
					},
				}},
			},
		},
	}, nil
}

// machineResourceList returns the CPU and the memory of a machine as a
// resource list of its own, so limits and requests share no quantity.
func machineResourceList(resources infrav1.PodVMResources) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    resources.CPU.DeepCopy(),
		corev1.ResourceMemory: resources.Memory.DeepCopy(),
	}
}

// podAffinity places a pod.
//
// The failure domain of the Machine becomes a required node rule. For a
// machine that has a place it is the recorded failure domain instead, see
// machineFailureDomain. The value names a value of the failure domain label
// of the cluster, or a host node when the cluster published its host nodes as
// failure domains. The rule accepts both, so it does not depend on which of
// the two the cluster published at the time.
//
// The term with the host name label is in each form of the rule, and
// podFailureDomain reads the failure domain of a pod from it. Keep the two in
// step.
//
// The pods of one cluster prefer different host nodes. The rule is a
// preference: a strict rule would keep the extra pod of a rollout from
// starting when every host node already has a pod.
func podAffinity(machine *infrav1.PodVMMachine, ownerMachine *clusterv1.Machine, infraCluster *infrav1.PodVMCluster) *corev1.Affinity {
	affinity := &corev1.Affinity{
		PodAntiAffinity: &corev1.PodAntiAffinity{
			PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
				Weight: 100,
				PodAffinityTerm: corev1.PodAffinityTerm{
					LabelSelector: &metav1.LabelSelector{
						MatchLabels: map[string]string{clusterv1.ClusterNameLabel: ownerMachine.Spec.ClusterName},
					},
					TopologyKey: infrav1.HostNameLabelKey,
				},
			}},
		},
	}

	failureDomain := machineFailureDomain(machine, ownerMachine)
	if failureDomain == "" {
		return affinity
	}

	labelKeys := []string{infraCluster.FailureDomainLabelKey()}
	if labelKeys[0] != infrav1.HostNameLabelKey {
		labelKeys = append(labelKeys, infrav1.HostNameLabelKey)
	}
	// Node selector terms are alternatives: a node matches when one of them
	// matches.
	terms := make([]corev1.NodeSelectorTerm, 0, len(labelKeys))
	for _, labelKey := range labelKeys {
		terms = append(terms, corev1.NodeSelectorTerm{
			MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key:      labelKey,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{failureDomain},
			}},
		})
	}
	affinity.NodeAffinity = &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms},
	}
	return affinity
}
