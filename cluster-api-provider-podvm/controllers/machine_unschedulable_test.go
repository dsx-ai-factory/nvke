// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/dsx-ai-factory/nvke/cluster-api-provider-podvm/api/v1alpha1"
)

const (
	testFailureDomain = "host-3"
	// testSchedulerText is a real text of the scheduler: the host node of
	// the failure domain had no free volume.
	testSchedulerText = "0/4 nodes are available: 1 node(s) didn't find available persistent volumes to bind, " +
		"1 node(s) had untolerated taint(s), 2 node(s) didn't match Pod's node affinity/selector."
)

// newMachineReconcilerInFailureDomain makes the reconciler for one machine
// whose owner Machine names the given failure domain. An empty value means
// that the Machine names none.
func newMachineReconcilerInFailureDomain(t *testing.T, failureDomain string) (*MachineReconciler, client.Client) {
	t.Helper()
	owner := newOwnerMachine()
	owner.Spec.FailureDomain = failureDomain
	return newMachineReconcilerForTest(t,
		newPodNamespace(), newInfraCluster(), newCAPICluster(), owner,
		newBootstrapDataSecret(testMachineName), newInfraMachine(testMachineName),
	)
}

func readyCondition(t *testing.T, machine *infrav1.PodVMMachine) metav1.Condition {
	t.Helper()
	condition := meta.FindStatusCondition(machine.Status.Conditions, infrav1.ReadyCondition)
	require.NotNil(t, condition, "no %s condition in %v", infrav1.ReadyCondition, machine.Status.Conditions)
	return *condition
}

// The NVKE controller matches the type, the status and the reason of this
// condition by their text. A change of one of them is a change of the contract
// with the NVKE controller.
func TestFailureDomainUnavailableIsTheTextThatTheNVKEControllerReads(t *testing.T) {
	require.Equal(t, "Ready", infrav1.ReadyCondition)
	require.Equal(t, "FailureDomainUnavailable", infrav1.FailureDomainUnavailableReason)
	require.Equal(t, "PodUnschedulable", infrav1.PodUnschedulableReason)
}

// A pod that the scheduler cannot place stays pending with no end. The machine
// reports it, so that the NVKE controller can show why a node waits and can
// place a control plane node in another failure domain.
func TestMachineReconcilerReportsAPodThatTheSchedulerCannotPlace(t *testing.T) {
	tests := []struct {
		name            string
		failureDomain   string
		scheduled       corev1.ConditionStatus
		schedulerReason string
		schedulerText   string
		wantReason      string
		wantMessage     string
	}{
		{
			name:            "the failure domain of the Machine has no room",
			failureDomain:   testFailureDomain,
			scheduled:       corev1.ConditionFalse,
			schedulerReason: corev1.PodReasonUnschedulable,
			schedulerText:   testSchedulerText,
			wantReason:      infrav1.FailureDomainUnavailableReason,
			wantMessage: `failure domain "host-3": Pod test-pods/test-cp-a1b2 cannot be scheduled: ` +
				testSchedulerText,
		},
		{
			name:            "the Machine names no failure domain",
			scheduled:       corev1.ConditionFalse,
			schedulerReason: corev1.PodReasonUnschedulable,
			schedulerText:   "0/4 nodes are available: 4 Insufficient memory.",
			wantReason:      infrav1.PodUnschedulableReason,
			wantMessage:     "Pod test-pods/test-cp-a1b2 cannot be scheduled: 0/4 nodes are available: 4 Insufficient memory.",
		},
		{
			name:            "the scheduler gives no text",
			failureDomain:   testFailureDomain,
			scheduled:       corev1.ConditionFalse,
			schedulerReason: corev1.PodReasonUnschedulable,
			wantReason:      infrav1.FailureDomainUnavailableReason,
			wantMessage: `failure domain "host-3": Pod test-pods/test-cp-a1b2 cannot be scheduled: ` +
				"the scheduler gave no message",
		},
		{
			name:            "the scheduler itself failed, which says nothing about room",
			failureDomain:   testFailureDomain,
			scheduled:       corev1.ConditionFalse,
			schedulerReason: corev1.PodReasonSchedulerError,
			schedulerText:   "running Bind plugin: the server is not reachable",
			wantReason:      infrav1.WaitingForPodReason,
			wantMessage:     "Pod test-pods/test-cp-a1b2 does not run yet",
		},
		{
			name:          "the pod has a node and does not run yet",
			failureDomain: testFailureDomain,
			scheduled:     corev1.ConditionTrue,
			wantReason:    infrav1.WaitingForPodReason,
			wantMessage:   "Pod test-pods/test-cp-a1b2 does not run yet",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reconciler, k8sClient := newMachineReconcilerInFailureDomain(t, test.failureDomain)
			reconcileMachine(t, reconciler, testMachineName)

			setPodScheduled(t, k8sClient, testMachineName, test.scheduled, test.schedulerReason, test.schedulerText)
			result := reconcileMachine(t, reconciler, testMachineName)

			// The event of the pod status starts the next reconcile.
			require.Equal(t, ctrl.Result{}, result)

			machine := getInfraMachine(t, k8sClient, testMachineName)
			condition := readyCondition(t, machine)
			require.Equal(t, metav1.ConditionFalse, condition.Status)
			require.Equal(t, test.wantReason, condition.Reason)
			require.Equal(t, test.wantMessage, condition.Message)
			require.Equal(t, machine.Generation, condition.ObservedGeneration)
			if test.wantReason == infrav1.FailureDomainUnavailableReason {
				// A caller that moves a Machine to another failure domain
				// matches this start of the message.
				require.True(t, strings.HasPrefix(condition.Message, `failure domain "`+test.failureDomain+`": `), condition.Message)
			}

			// The machine is not a node: nothing tells the NVKE controller
			// where to call it. The address stays held for it.
			require.Empty(t, machine.Status.Addresses)
			require.Empty(t, machine.Spec.ProviderID)
			require.Nil(t, machine.Status.Initialization.Provisioned)
			require.Equal(t, testFirstAddress, machine.Status.Address)

			// The provider leaves the pod to the scheduler.
			require.True(t, getPod(t, k8sClient, testMachineName).DeletionTimestamp.IsZero())
		})
	}
}

// A pod that the scheduler has not looked at yet has no PodScheduled
// condition. It is not reported as a pod with no place.
func TestMachineReconcilerWaitsForAPodThatTheSchedulerHasNotLookedAt(t *testing.T) {
	reconciler, k8sClient := newMachineReconcilerInFailureDomain(t, testFailureDomain)
	reconcileMachine(t, reconciler, testMachineName)

	setPodPhase(t, k8sClient, testMachineName, corev1.PodPending)
	reconcileMachine(t, reconciler, testMachineName)

	requireReadyCondition(t, getInfraMachine(t, k8sClient, testMachineName).Status.Conditions,
		metav1.ConditionFalse, infrav1.WaitingForPodReason)
}

// When a place gets free the scheduler gives the pod a node. The reason goes
// away at once, and the machine comes up the usual way.
func TestMachineReconcilerDropsTheReasonWhenThePodGetsANode(t *testing.T) {
	reconciler, k8sClient := newMachineReconcilerInFailureDomain(t, testFailureDomain)
	reconcileMachine(t, reconciler, testMachineName)

	setPodScheduled(t, k8sClient, testMachineName, corev1.ConditionFalse, corev1.PodReasonUnschedulable, testSchedulerText)
	reconcileMachine(t, reconciler, testMachineName)
	requireReadyCondition(t, getInfraMachine(t, k8sClient, testMachineName).Status.Conditions,
		metav1.ConditionFalse, infrav1.FailureDomainUnavailableReason)
	firstPod := getPod(t, k8sClient, testMachineName)

	// The pod has a node and pulls its image.
	setPodScheduled(t, k8sClient, testMachineName, corev1.ConditionTrue, "", "")
	reconcileMachine(t, reconciler, testMachineName)
	condition := readyCondition(t, getInfraMachine(t, k8sClient, testMachineName))
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, infrav1.WaitingForPodReason, condition.Reason)
	require.NotContains(t, condition.Message, testFailureDomain)

	// The virtual machine boots.
	setPodPhase(t, k8sClient, testMachineName, corev1.PodRunning)
	reconcileMachine(t, reconciler, testMachineName)
	requireReadyCondition(t, getInfraMachine(t, k8sClient, testMachineName).Status.Conditions,
		metav1.ConditionFalse, infrav1.WaitingForNodeAgentReason)

	// The node agent answers.
	startNodeAgent(t, k8sClient, testMachineName)
	reconcileMachine(t, reconciler, testMachineName)
	machine := getInfraMachine(t, k8sClient, testMachineName)
	requireReadyCondition(t, machine.Status.Conditions, metav1.ConditionTrue, infrav1.PodRunningReason)
	require.Equal(t, testProviderID, machine.Spec.ProviderID)
	require.True(t, *machine.Status.Initialization.Provisioned)

	// It is the pod from before. The provider made no new one.
	require.Equal(t, firstPod.UID, getPod(t, k8sClient, testMachineName).UID)
}

// The scheduler changes its text when the host cluster changes. The condition
// follows the text, and a reconcile with the same text writes nothing.
func TestMachineReconcilerFollowsTheTextOfTheScheduler(t *testing.T) {
	reconciler, k8sClient := newMachineReconcilerInFailureDomain(t, testFailureDomain)
	reconcileMachine(t, reconciler, testMachineName)

	setPodScheduled(t, k8sClient, testMachineName, corev1.ConditionFalse, corev1.PodReasonUnschedulable, testSchedulerText)
	reconcileMachine(t, reconciler, testMachineName)
	first := getInfraMachine(t, k8sClient, testMachineName)

	reconcileMachine(t, reconciler, testMachineName)
	second := getInfraMachine(t, k8sClient, testMachineName)
	require.Equal(t, first.ResourceVersion, second.ResourceVersion)

	laterText := "0/4 nodes are available: 1 Insufficient cpu, 3 node(s) didn't match Pod's node affinity/selector."
	setPodScheduled(t, k8sClient, testMachineName, corev1.ConditionFalse, corev1.PodReasonUnschedulable, laterText)
	reconcileMachine(t, reconciler, testMachineName)

	third := getInfraMachine(t, k8sClient, testMachineName)
	condition := readyCondition(t, third)
	require.Equal(t, infrav1.FailureDomainUnavailableReason, condition.Reason)
	require.Contains(t, condition.Message, laterText)
	require.NotContains(t, condition.Message, testSchedulerText)
	// The status did not change, so the time of the last change stays. The
	// NVKE controller counts from its own record how long a node waits.
	require.Equal(t, readyCondition(t, first).LastTransitionTime, condition.LastTransitionTime)
}

// The pod of a provisioned machine was lost, and the new pod finds no place.
// The machine reports it and keeps what the NVKE controller knows the node by.
func TestMachineReconcilerReportsALostPodWithNoPlaceAndKeepsTheNode(t *testing.T) {
	reconciler, k8sClient := newMachineReconcilerInFailureDomain(t, testFailureDomain)
	reconcileUntilNodeAgentAnswers(t, reconciler, k8sClient, testMachineName)

	require.NoError(t, k8sClient.Delete(context.Background(), getPod(t, k8sClient, testMachineName)))
	reconcileMachine(t, reconciler, testMachineName)
	setPodScheduled(t, k8sClient, testMachineName, corev1.ConditionFalse, corev1.PodReasonUnschedulable, testSchedulerText)
	reconcileMachine(t, reconciler, testMachineName)

	machine := getInfraMachine(t, k8sClient, testMachineName)
	requireReadyCondition(t, machine.Status.Conditions, metav1.ConditionFalse, infrav1.FailureDomainUnavailableReason)
	require.Equal(t, []clusterv1.MachineAddress{
		{Type: clusterv1.MachineInternalIP, Address: testFirstAddress},
	}, machine.Status.Addresses)
	require.Equal(t, testProviderID, machine.Spec.ProviderID)
	require.True(t, *machine.Status.Initialization.Provisioned)
}

// The report names the failure domain in which the scheduler tried the pod.
// That is the node rule of the pod. The Machine can name another failure
// domain by then, and the pod was never tried there.
func TestMachineReconcilerNamesTheFailureDomainOfThePodAndNotOfTheMachine(t *testing.T) {
	const otherFailureDomain = "host-1"

	tests := []struct {
		name string
		// builtFor is the failure domain of the Machine when the provider
		// makes the pod, and namedNow is the one it names at the report.
		builtFor        string
		namedNow        string
		wantReason      string
		wantMessage     string
		wantNotInReport string
	}{
		{
			name:       "the Machine names another failure domain",
			builtFor:   testFailureDomain,
			namedNow:   otherFailureDomain,
			wantReason: infrav1.FailureDomainUnavailableReason,
			wantMessage: `failure domain "host-3": Pod test-pods/test-cp-a1b2 cannot be scheduled: ` +
				testSchedulerText,
			wantNotInReport: otherFailureDomain,
		},
		{
			name:       "the Machine names no failure domain any more",
			builtFor:   testFailureDomain,
			wantReason: infrav1.FailureDomainUnavailableReason,
			wantMessage: `failure domain "host-3": Pod test-pods/test-cp-a1b2 cannot be scheduled: ` +
				testSchedulerText,
		},
		{
			name:            "the pod has no node rule, and the Machine names a failure domain",
			namedNow:        otherFailureDomain,
			wantReason:      infrav1.PodUnschedulableReason,
			wantMessage:     "Pod test-pods/test-cp-a1b2 cannot be scheduled: " + testSchedulerText,
			wantNotInReport: otherFailureDomain,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// The machine is provisioned and its pod was lost. The provider
			// makes the pod again and leaves it to the scheduler.
			reconciler, k8sClient := newMachineReconcilerInFailureDomain(t, test.builtFor)
			reconcileUntilNodeAgentAnswers(t, reconciler, k8sClient, testMachineName)
			require.NoError(t, k8sClient.Delete(context.Background(), getPod(t, k8sClient, testMachineName)))
			reconcileMachine(t, reconciler, testMachineName)
			setPodScheduled(t, k8sClient, testMachineName, corev1.ConditionFalse, corev1.PodReasonUnschedulable, testSchedulerText)
			markKept(t, k8sClient, &corev1.Pod{}, testMachineName)

			setMachineFailureDomain(t, k8sClient, testMachineName, test.namedNow)
			reconcileMachine(t, reconciler, testMachineName)

			condition := readyCondition(t, getInfraMachine(t, k8sClient, testMachineName))
			require.Equal(t, metav1.ConditionFalse, condition.Status)
			require.Equal(t, test.wantReason, condition.Reason)
			require.Equal(t, test.wantMessage, condition.Message)
			if test.wantNotInReport != "" {
				require.NotContains(t, condition.Message, test.wantNotInReport)
			}

			// The pod of a provisioned machine stays as it is.
			requireKept(t, k8sClient, &corev1.Pod{}, testMachineName)
		})
	}
}

// A caller can move a Machine to another failure domain in place. A pod that
// waits for a node cannot follow, because Kubernetes does not let its node
// rule change. So the provider deletes it and makes it again with the rule of
// the new failure domain. The machine keeps its name, its address and its
// volume claims.
func TestMachineReconcilerMakesAWaitingPodAgainForTheNewFailureDomain(t *testing.T) {
	const otherFailureDomain = "host-1"
	otherTerms := []corev1.NodeSelectorTerm{
		nodeTerm("topology.kubernetes.io/zone", otherFailureDomain),
		nodeTerm("kubernetes.io/hostname", otherFailureDomain),
	}

	tests := []struct {
		name string
		from string
		to   string
		// notLookedAt leaves the first pod as the provider made it: the
		// scheduler has not looked at it. Otherwise the scheduler found no
		// node for it.
		notLookedAt bool
		wantDeleted string
		wantTerms   []corev1.NodeSelectorTerm
		// wantLater is the report when the new pod finds no node either.
		wantLaterReason  string
		wantLaterMessage string
	}{
		{
			name: "the pod has no place in the first failure domain",
			from: testFailureDomain,
			to:   otherFailureDomain,
			wantDeleted: "Pod test-pods/test-cp-a1b2 is being deleted, a new pod follows: " +
				`the pod was built for the failure domain "host-3", and the Machine names "host-1" now`,
			wantTerms:       otherTerms,
			wantLaterReason: infrav1.FailureDomainUnavailableReason,
			wantLaterMessage: `failure domain "host-1": Pod test-pods/test-cp-a1b2 cannot be scheduled: ` +
				testSchedulerText,
		},
		{
			name:        "the scheduler has not looked at the pod yet",
			from:        testFailureDomain,
			to:          otherFailureDomain,
			notLookedAt: true,
			wantDeleted: "Pod test-pods/test-cp-a1b2 is being deleted, a new pod follows: " +
				`the pod was built for the failure domain "host-3", and the Machine names "host-1" now`,
			wantTerms:       otherTerms,
			wantLaterReason: infrav1.FailureDomainUnavailableReason,
			wantLaterMessage: `failure domain "host-1": Pod test-pods/test-cp-a1b2 cannot be scheduled: ` +
				testSchedulerText,
		},
		{
			name: "the Machine names no failure domain any more",
			from: testFailureDomain,
			wantDeleted: "Pod test-pods/test-cp-a1b2 is being deleted, a new pod follows: " +
				`the pod was built for the failure domain "host-3", and the Machine names "" now`,
			wantLaterReason:  infrav1.PodUnschedulableReason,
			wantLaterMessage: "Pod test-pods/test-cp-a1b2 cannot be scheduled: " + testSchedulerText,
		},
		{
			name: "the Machine names a failure domain for the first time",
			to:   otherFailureDomain,
			wantDeleted: "Pod test-pods/test-cp-a1b2 is being deleted, a new pod follows: " +
				`the pod was built for the failure domain "", and the Machine names "host-1" now`,
			wantTerms:       otherTerms,
			wantLaterReason: infrav1.FailureDomainUnavailableReason,
			wantLaterMessage: `failure domain "host-1": Pod test-pods/test-cp-a1b2 cannot be scheduled: ` +
				testSchedulerText,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reconciler, k8sClient := newMachineReconcilerInFailureDomain(t, test.from)
			reconcileMachine(t, reconciler, testMachineName)
			if !test.notLookedAt {
				setPodScheduled(t, k8sClient, testMachineName, corev1.ConditionFalse, corev1.PodReasonUnschedulable, testSchedulerText)
				reconcileMachine(t, reconciler, testMachineName)
			}
			markKept(t, k8sClient, &corev1.Pod{}, testMachineName)
			firstPod := getPod(t, k8sClient, testMachineName)
			markKept(t, k8sClient, &corev1.PersistentVolumeClaim{}, varClaimName(testMachineName))
			markKept(t, k8sClient, &corev1.PersistentVolumeClaim{}, etcdClaimName(testMachineName))
			markKept(t, k8sClient, &corev1.Secret{}, bootstrapSecretName(testMachineName))

			// The caller moves the Machine. The provider deletes the pod.
			setMachineFailureDomain(t, k8sClient, testMachineName, test.to)
			result := reconcileMachine(t, reconciler, testMachineName)

			// The event of the pod delete starts the next reconcile.
			require.Equal(t, ctrl.Result{}, result)
			requireGone(t, k8sClient, &corev1.Pod{}, testMachineName)
			condition := readyCondition(t, getInfraMachine(t, k8sClient, testMachineName))
			require.Equal(t, metav1.ConditionFalse, condition.Status)
			require.Equal(t, infrav1.WaitingForPodReason, condition.Reason)
			require.Equal(t, test.wantDeleted, condition.Message)

			// The next reconcile makes the pod again.
			reconcileMachine(t, reconciler, testMachineName)
			newPod := getPod(t, k8sClient, testMachineName)
			require.NotContains(t, newPod.Annotations, keptAnnotation)
			require.Equal(t, firstPod.Name, newPod.Name)
			require.Equal(t, firstPod.Namespace, newPod.Namespace)
			require.Equal(t, firstPod.Labels, newPod.Labels)

			// It has the node rule of the new failure domain.
			if test.wantTerms == nil {
				require.Nil(t, newPod.Spec.Affinity.NodeAffinity)
			} else {
				require.Equal(t, test.wantTerms,
					newPod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms)
			}
			require.Equal(t, test.to, podFailureDomain(newPod))

			// Nothing else differs: the same address, the same hardware
			// address, the same claims and the same copy of the bootstrap data.
			require.Equal(t, firstPod.Annotations[networksAnnotation], newPod.Annotations[networksAnnotation])
			require.Contains(t, newPod.Annotations[networksAnnotation], `"ips":["172.28.1.1/16"]`)
			require.Contains(t, newPod.Annotations[networksAnnotation], `"mac":"02:00:ac:1c:01:01"`)
			wantSpec := firstPod.Spec.DeepCopy()
			wantSpec.Affinity.NodeAffinity = newPod.Spec.Affinity.NodeAffinity
			require.Equal(t, *wantSpec, newPod.Spec)
			requireKept(t, k8sClient, &corev1.PersistentVolumeClaim{}, varClaimName(testMachineName))
			requireKept(t, k8sClient, &corev1.PersistentVolumeClaim{}, etcdClaimName(testMachineName))
			requireKept(t, k8sClient, &corev1.Secret{}, bootstrapSecretName(testMachineName))

			machine := getInfraMachine(t, k8sClient, testMachineName)
			require.Equal(t, testFirstAddress, machine.Status.Address)
			require.Equal(t, testFirstMAC, machine.Status.HardwareAddress)
			require.Equal(t, testPodNamespace, machine.Status.PodNamespace)
			require.Equal(t, testMachineName, machine.Status.PodName)
			require.Empty(t, machine.Status.Addresses)
			require.Empty(t, machine.Spec.ProviderID)
			require.Nil(t, machine.Status.Initialization.Provisioned)
			requireReadyCondition(t, machine.Status.Conditions, metav1.ConditionFalse, infrav1.WaitingForPodReason)

			// The new pod can find no node either. Only now does a report
			// name the new failure domain, and the provider leaves the pod to
			// the scheduler.
			setPodScheduled(t, k8sClient, testMachineName, corev1.ConditionFalse, corev1.PodReasonUnschedulable, testSchedulerText)
			markKept(t, k8sClient, &corev1.Pod{}, testMachineName)
			reconcileMachine(t, reconciler, testMachineName)
			condition = readyCondition(t, getInfraMachine(t, k8sClient, testMachineName))
			require.Equal(t, test.wantLaterReason, condition.Reason)
			require.Equal(t, test.wantLaterMessage, condition.Message)
			requireKept(t, k8sClient, &corev1.Pod{}, testMachineName)
		})
	}
}

// A pod that has a node stays where it is, also when the Machine names another
// failure domain. A Machine with no failure domain changes nothing either.
func TestMachineReconcilerLeavesThePodWhenItDoesNotWaitInAnotherFailureDomain(t *testing.T) {
	const otherFailureDomain = "host-1"

	tests := []struct {
		name string
		from string
		to   string
		// prepare brings the pod of a new machine to its state.
		prepare    func(t *testing.T, reconciler *MachineReconciler, k8sClient client.Client)
		wantStatus metav1.ConditionStatus
		wantReason string
	}{
		{
			name: "the pod has a node and does not run yet",
			from: testFailureDomain,
			to:   otherFailureDomain,
			prepare: func(t *testing.T, reconciler *MachineReconciler, k8sClient client.Client) {
				reconcileMachine(t, reconciler, testMachineName)
				bindPod(t, k8sClient, testMachineName, testFailureDomain)
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: infrav1.WaitingForPodReason,
		},
		{
			name: "the pod runs, and the node agent does not answer yet",
			from: testFailureDomain,
			to:   otherFailureDomain,
			prepare: func(t *testing.T, reconciler *MachineReconciler, k8sClient client.Client) {
				reconcileMachine(t, reconciler, testMachineName)
				bindPod(t, k8sClient, testMachineName, testFailureDomain)
				setPodPhase(t, k8sClient, testMachineName, corev1.PodRunning)
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: infrav1.WaitingForNodeAgentReason,
		},
		{
			name: "the node is up",
			from: testFailureDomain,
			to:   otherFailureDomain,
			prepare: func(t *testing.T, reconciler *MachineReconciler, k8sClient client.Client) {
				reconcileMachine(t, reconciler, testMachineName)
				bindPod(t, k8sClient, testMachineName, testFailureDomain)
				startNodeAgent(t, k8sClient, testMachineName)
				reconcileMachine(t, reconciler, testMachineName)
			},
			wantStatus: metav1.ConditionTrue,
			wantReason: infrav1.PodRunningReason,
		},
		{
			name: "the Machine names no failure domain, and the pod has no place",
			prepare: func(t *testing.T, reconciler *MachineReconciler, k8sClient client.Client) {
				reconcileMachine(t, reconciler, testMachineName)
				setPodScheduled(t, k8sClient, testMachineName, corev1.ConditionFalse, corev1.PodReasonUnschedulable, testSchedulerText)
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: infrav1.PodUnschedulableReason,
		},
		{
			name: "the Machine names no failure domain, and the scheduler has not looked at the pod yet",
			prepare: func(t *testing.T, reconciler *MachineReconciler, k8sClient client.Client) {
				reconcileMachine(t, reconciler, testMachineName)
			},
			wantStatus: metav1.ConditionFalse,
			wantReason: infrav1.WaitingForPodReason,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reconciler, k8sClient := newMachineReconcilerInFailureDomain(t, test.from)
			test.prepare(t, reconciler, k8sClient)
			markKept(t, k8sClient, &corev1.Pod{}, testMachineName)

			setMachineFailureDomain(t, k8sClient, testMachineName, test.to)
			reconcileMachine(t, reconciler, testMachineName)

			requireKept(t, k8sClient, &corev1.Pod{}, testMachineName)
			pod := getPod(t, k8sClient, testMachineName)
			require.True(t, pod.DeletionTimestamp.IsZero())
			require.Equal(t, test.from, podFailureDomain(pod))

			condition := readyCondition(t, getInfraMachine(t, k8sClient, testMachineName))
			require.Equal(t, test.wantStatus, condition.Status)
			require.Equal(t, test.wantReason, condition.Reason)
			if test.to != "" {
				require.NotContains(t, condition.Message, test.to)
			}
		})
	}
}

// A bound volume claim ties the node to the place of its volume. A pod with
// the node rule of another failure domain could never start there. So the pod
// of such a machine keeps its rule, and the report still names the failure
// domain of the pod. The caller then sees no report for the failure domain
// that the Machine names, and it does not move the node again.
func TestMachineReconcilerLeavesAWaitingPodWhenAVolumeClaimIsBound(t *testing.T) {
	const otherFailureDomain = "host-1"

	tests := []struct {
		name string
		// boundClaim is the claim that names a volume. With "" no claim does.
		boundClaim string
		// notLookedAt leaves the pod as the provider made it: the scheduler
		// has not looked at it. Otherwise the scheduler found no node for it.
		notLookedAt bool
		wantKept    bool
		wantReason  string
		wantMessage string
	}{
		{
			name:       "the var claim is bound, and the pod has no place",
			boundClaim: varClaimName(testMachineName),
			wantKept:   true,
			wantReason: infrav1.FailureDomainUnavailableReason,
			wantMessage: `failure domain "host-3": Pod test-pods/test-cp-a1b2 cannot be scheduled: ` +
				strings.TrimSuffix(testSchedulerText, ".") +
				". The volume claim test-cp-a1b2-var of the machine is bound, " +
				`so the pod stays in the failure domain "host-3" and does not follow the Machine to "host-1"`,
		},
		{
			name:        "the etcd claim is bound, and the scheduler has not looked at the pod yet",
			boundClaim:  etcdClaimName(testMachineName),
			notLookedAt: true,
			wantKept:    true,
			wantReason:  infrav1.WaitingForPodReason,
			wantMessage: "Pod test-pods/test-cp-a1b2 does not run yet" +
				". The volume claim test-cp-a1b2-etcd of the machine is bound, " +
				`so the pod stays in the failure domain "host-3" and does not follow the Machine to "host-1"`,
		},
		{
			name:       "no claim is bound",
			wantKept:   false,
			wantReason: infrav1.WaitingForPodReason,
			wantMessage: "Pod test-pods/test-cp-a1b2 is being deleted, a new pod follows: " +
				`the pod was built for the failure domain "host-3", and the Machine names "host-1" now`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reconciler, k8sClient := newMachineReconcilerInFailureDomain(t, testFailureDomain)
			reconcileMachine(t, reconciler, testMachineName)
			if !test.notLookedAt {
				setPodScheduled(t, k8sClient, testMachineName, corev1.ConditionFalse, corev1.PodReasonUnschedulable, testSchedulerText)
				reconcileMachine(t, reconciler, testMachineName)
			}
			if test.boundClaim != "" {
				bindClaim(t, k8sClient, test.boundClaim)
			}
			markKept(t, k8sClient, &corev1.Pod{}, testMachineName)

			setMachineFailureDomain(t, k8sClient, testMachineName, otherFailureDomain)
			result := reconcileMachine(t, reconciler, testMachineName)

			require.Equal(t, ctrl.Result{}, result)
			machine := getInfraMachine(t, k8sClient, testMachineName)
			condition := readyCondition(t, machine)
			require.Equal(t, metav1.ConditionFalse, condition.Status)
			require.Equal(t, test.wantReason, condition.Reason)
			require.Equal(t, test.wantMessage, condition.Message)
			// No report is about the failure domain that the Machine names.
			require.NotContains(t, condition.Message, `failure domain "host-1"`)

			if !test.wantKept {
				requireGone(t, k8sClient, &corev1.Pod{}, testMachineName)
				return
			}
			requireKept(t, k8sClient, &corev1.Pod{}, testMachineName)
			require.Equal(t, testFailureDomain, podFailureDomain(getPod(t, k8sClient, testMachineName)))

			// The state stays, and a second reconcile writes nothing.
			reconcileMachine(t, reconciler, testMachineName)
			requireKept(t, k8sClient, &corev1.Pod{}, testMachineName)
			require.Equal(t, machine.ResourceVersion, getInfraMachine(t, k8sClient, testMachineName).ResourceVersion)
		})
	}
}

// bindClaim plays the part of the host cluster that bound a volume claim to a
// volume.
func bindClaim(t *testing.T, k8sClient client.Client, name string) {
	t.Helper()
	claim := &corev1.PersistentVolumeClaim{}
	objectInPodNamespace(t, k8sClient, claim, name)
	claim.Spec.VolumeName = "volume-of-" + name
	claim.Status.Phase = corev1.ClaimBound
	require.NoError(t, k8sClient.Update(context.Background(), claim))
}

// The scheduler can place the pod after the provider read it, and the cache of
// the provider then shows the pod with no node. The API server refuses the
// delete of a pod that changed, so the pod with a node stays. Until the cache
// follows, the report still names the failure domain of the pod.
func TestMachineReconcilerDoesNotDeleteAPodThatGotANodeAfterTheRead(t *testing.T) {
	const otherFailureDomain = "host-1"
	reconciler, k8sClient := newMachineReconcilerInFailureDomain(t, testFailureDomain)
	reconcileMachine(t, reconciler, testMachineName)
	setPodScheduled(t, k8sClient, testMachineName, corev1.ConditionFalse, corev1.PodReasonUnschedulable, testSchedulerText)
	reconcileMachine(t, reconciler, testMachineName)
	reported := readyCondition(t, getInfraMachine(t, k8sClient, testMachineName))
	require.Equal(t, infrav1.FailureDomainUnavailableReason, reported.Reason)

	// What the cache shows: the pod with no node. What the API server holds:
	// the pod with a node.
	podOfTheRead := getPod(t, k8sClient, testMachineName)
	bindPod(t, k8sClient, testMachineName, testFailureDomain)
	markKept(t, k8sClient, &corev1.Pod{}, testMachineName)
	setMachineFailureDomain(t, k8sClient, testMachineName, otherFailureDomain)
	reconciler.client = &stalePodClient{Client: k8sClient, pod: podOfTheRead}

	result := reconcileMachine(t, reconciler, testMachineName)

	require.Equal(t, ctrl.Result{RequeueAfter: retryNow}, result)
	requireKept(t, k8sClient, &corev1.Pod{}, testMachineName)
	require.Equal(t, testFailureDomain, getPod(t, k8sClient, testMachineName).Spec.NodeName)
	condition := readyCondition(t, getInfraMachine(t, k8sClient, testMachineName))
	require.Equal(t, reported, condition)
	require.Contains(t, condition.Message, `failure domain "host-3"`)
	require.NotContains(t, condition.Message, otherFailureDomain)

	// The cache follows. The pod has a node, so it stays.
	reconciler.client = k8sClient
	reconcileMachine(t, reconciler, testMachineName)
	requireKept(t, k8sClient, &corev1.Pod{}, testMachineName)
	condition = readyCondition(t, getInfraMachine(t, k8sClient, testMachineName))
	require.Equal(t, infrav1.WaitingForPodReason, condition.Reason)
	require.NotContains(t, condition.Message, otherFailureDomain)
}

// stalePodClient shows a pod as it was at an earlier read, the way a cache
// that lags does. Each other read and each write goes to the API server.
type stalePodClient struct {
	client.Client
	pod *corev1.Pod
}

func (c *stalePodClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if pod, isPod := obj.(*corev1.Pod); isPod {
		c.pod.DeepCopyInto(pod)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// The delete call names the UID and the resource version of the pod that the
// caller saw. The API server then refuses the call for a new pod with the same
// name and for a pod that changed, for example a pod that got a node. The fake
// client does not check the UID, so the test also reads the call.
func TestDeletePodWithNoNodeDeletesOnlyThePodThatTheCallerSaw(t *testing.T) {
	tests := []struct {
		name string
		// change is what happens to the pod between the read and the delete.
		change      func(t *testing.T, k8sClient client.Client)
		wantDeleted bool
		wantGone    bool
	}{
		{
			name:        "the pod is as the caller saw it",
			change:      func(*testing.T, client.Client) {},
			wantDeleted: true,
			wantGone:    true,
		},
		{
			name: "the pod got a node after the read",
			change: func(t *testing.T, k8sClient client.Client) {
				bindPod(t, k8sClient, testMachineName, testFailureDomain)
			},
			wantDeleted: false,
			wantGone:    false,
		},
		{
			name: "the pod is gone already",
			change: func(t *testing.T, k8sClient client.Client) {
				require.NoError(t, k8sClient.Delete(context.Background(), getPod(t, k8sClient, testMachineName)))
			},
			wantDeleted: true,
			wantGone:    true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reconciler, k8sClient := newMachineReconcilerForTest(t, &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: testPodNamespace, Name: testMachineName, UID: "uid-of-the-pod"},
			})
			deletes := &deleteRecorder{Client: k8sClient}
			reconciler.client = deletes
			pod := getPod(t, k8sClient, testMachineName)
			require.NotEmpty(t, pod.ResourceVersion)
			test.change(t, k8sClient)

			deleted, err := reconciler.deletePodWithNoNode(context.Background(), pod)

			require.NoError(t, err)
			require.Equal(t, test.wantDeleted, deleted)
			require.Equal(t, []*metav1.Preconditions{{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}}, deletes.preconditions)
			if test.wantGone {
				requireGone(t, k8sClient, &corev1.Pod{}, testMachineName)
			} else {
				require.Equal(t, testFailureDomain, getPod(t, k8sClient, testMachineName).Spec.NodeName)
			}
		})
	}
}

// bindPod plays the part of the scheduler that found a node for a pod. The
// API server then writes the node name of the pod and the condition
// PodScheduled with the status True.
func bindPod(t *testing.T, k8sClient client.Client, name, node string) {
	t.Helper()
	pod := getPod(t, k8sClient, name)
	pod.Spec.NodeName = node
	require.NoError(t, k8sClient.Update(context.Background(), pod))
	setPodScheduled(t, k8sClient, name, corev1.ConditionTrue, "", "")
}

// setMachineFailureDomain plays the part of a caller that moves a Machine to
// another failure domain in place: it changes spec.failureDomain of the
// Machine and deletes nothing.
func setMachineFailureDomain(t *testing.T, k8sClient client.Client, name, failureDomain string) {
	t.Helper()
	owner := &clusterv1.Machine{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{Namespace: testNamespace, Name: name}, owner))
	owner.Spec.FailureDomain = failureDomain
	require.NoError(t, k8sClient.Update(context.Background(), owner))
}

// The provider reads the failure domain of a pod from the node rule that it
// wrote. A pod of an earlier version of the provider has the same rule.
func TestPodFailureDomain(t *testing.T) {
	podWithTerms := func(terms ...corev1.NodeSelectorTerm) *corev1.Pod {
		return &corev1.Pod{Spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: terms},
		}}}}
	}
	// A requirement that an admission step of the host cluster added.
	archRequirement := corev1.NodeSelectorRequirement{
		Key: "kubernetes.io/arch", Operator: corev1.NodeSelectorOpIn, Values: []string{"arm64"},
	}

	tests := []struct {
		name string
		pod  *corev1.Pod
		want string
	}{
		{name: "no affinity", pod: &corev1.Pod{}, want: ""},
		{
			name: "the spread rule of the pods only",
			pod:  &corev1.Pod{Spec: corev1.PodSpec{Affinity: &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{}}}},
			want: "",
		},
		{
			name: "a node preference and no required rule",
			pod:  &corev1.Pod{Spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{}}}},
			want: "",
		},
		{
			name: "the rule of the default label key",
			pod:  podWithTerms(nodeTerm("topology.kubernetes.io/zone", "zone-a"), nodeTerm("kubernetes.io/hostname", "zone-a")),
			want: "zone-a",
		},
		{
			name: "the rule of a cluster with the host name label as the key",
			pod:  podWithTerms(nodeTerm("kubernetes.io/hostname", "host-2")),
			want: "host-2",
		},
		{
			name: "another requirement in each term",
			pod: podWithTerms(
				corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
					archRequirement, nodeTerm("example.com/rack", "rack-7").MatchExpressions[0],
				}},
				corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{
					archRequirement, nodeTerm("kubernetes.io/hostname", "rack-7").MatchExpressions[0],
				}},
			),
			want: "rack-7",
		},
		{
			name: "a rule that the provider did not write",
			pod:  podWithTerms(corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{archRequirement}}),
			want: "",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, podFailureDomain(test.pod))
		})
	}
}

func TestPodUnschedulable(t *testing.T) {
	scheduled := func(status corev1.ConditionStatus, reason, message string) corev1.PodCondition {
		return corev1.PodCondition{Type: corev1.PodScheduled, Status: status, Reason: reason, Message: message}
	}

	tests := []struct {
		name       string
		conditions []corev1.PodCondition
		wantText   string
		want       bool
	}{
		{name: "no condition", want: false},
		{
			name:       "the scheduler found no node",
			conditions: []corev1.PodCondition{scheduled(corev1.ConditionFalse, corev1.PodReasonUnschedulable, "no node")},
			wantText:   "no node",
			want:       true,
		},
		{
			name: "the condition is not the first one",
			conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable},
				scheduled(corev1.ConditionFalse, corev1.PodReasonUnschedulable, "no node"),
			},
			wantText: "no node",
			want:     true,
		},
		{
			name:       "the scheduler failed",
			conditions: []corev1.PodCondition{scheduled(corev1.ConditionFalse, corev1.PodReasonSchedulerError, "bind failed")},
			wantText:   "bind failed",
			want:       false,
		},
		{
			name:       "the pod has a node",
			conditions: []corev1.PodCondition{scheduled(corev1.ConditionTrue, "", "")},
			want:       false,
		},
		{
			name:       "the reason on a pod that has a node",
			conditions: []corev1.PodCondition{scheduled(corev1.ConditionTrue, corev1.PodReasonUnschedulable, "")},
			want:       false,
		},
		{
			name: "the reason on another condition",
			conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionFalse, Reason: corev1.PodReasonUnschedulable},
			},
			want: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodPending, Conditions: test.conditions}}

			text, unschedulable := podUnschedulable(pod)

			require.Equal(t, test.want, unschedulable)
			require.Equal(t, test.wantText, text)
		})
	}
}
