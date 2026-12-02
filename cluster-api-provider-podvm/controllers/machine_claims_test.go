// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1 "github.com/dsx-ai-factory/nvke/cluster-api-provider-podvm/api/v1alpha1"
)

func getClaim(t *testing.T, k8sClient client.Client, name string) *corev1.PersistentVolumeClaim {
	t.Helper()
	claim := &corev1.PersistentVolumeClaim{}
	objectInPodNamespace(t, k8sClient, claim, name)
	return claim
}

// claimRecord returns the record that names the two volume claims as the API
// server holds them now.
func claimRecord(t *testing.T, k8sClient client.Client) *infrav1.PodVMVolumeClaimsStatus {
	t.Helper()
	return &infrav1.PodVMVolumeClaimsStatus{
		VarUID:  getClaim(t, k8sClient, varClaimName(testMachineName)).UID,
		EtcdUID: getClaim(t, k8sClient, etcdClaimName(testMachineName)).UID,
	}
}

// forgetClaimRecord takes the record of the volume claims from the machine.
// The machine is then a machine that was made before the provider kept the
// record.
func forgetClaimRecord(t *testing.T, k8sClient client.Client) {
	t.Helper()
	machine := getInfraMachine(t, k8sClient, testMachineName)
	machine.Status.VolumeClaims = nil
	require.NoError(t, k8sClient.Status().Update(context.Background(), machine))
}

// claimUIDs returns the UID of each volume claim of the pod namespace by its
// name. Two equal results mean that no claim was made, deleted or replaced in
// between.
func claimUIDs(t *testing.T, k8sClient client.Client) map[string]types.UID {
	t.Helper()
	claims := &corev1.PersistentVolumeClaimList{}
	require.NoError(t, k8sClient.List(context.Background(), claims, client.InNamespace(testPodNamespace)))
	uids := make(map[string]types.UID, len(claims.Items))
	for i := range claims.Items {
		uids[claims.Items[i].Name] = claims.Items[i].UID
	}
	return uids
}

func deleteClaim(t *testing.T, k8sClient client.Client, name string) {
	t.Helper()
	require.NoError(t, k8sClient.Delete(context.Background(), getClaim(t, k8sClient, name)))
}

// replaceClaim plays something that makes a claim with the name of a claim
// that is gone. The API server gives the new claim another UID.
func replaceClaim(t *testing.T, k8sClient client.Client, name string, labels map[string]string) {
	t.Helper()
	old := getClaim(t, k8sClient, name)
	deleteClaim(t, k8sClient, name)
	replacement := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testPodNamespace, Labels: labels},
		Spec:       old.Spec,
	}
	require.NoError(t, k8sClient.Create(context.Background(), replacement))
}

// losePod plays the loss of the pod of the machine.
func losePod(t *testing.T, k8sClient client.Client) {
	t.Helper()
	require.NoError(t, k8sClient.Delete(context.Background(), getPod(t, k8sClient, testMachineName)))
	requireGone(t, k8sClient, &corev1.Pod{}, testMachineName)
}

// A guest can write to a volume claim only from the start of a pod that mounts
// it. So the record of the two claims is in the API server before the create
// call of the first pod. A machine with no record then has no state on a
// claim, and a machine with the record can have some.
func TestMachineReconcilerRecordsTheVolumeClaimsBeforeItMakesThePod(t *testing.T) {
	k8sClient := newFakeClient(t, machineObjects(newInfraMachine(testMachineName))...)

	// atPodCreate is the record of the API server at the create call of the
	// pod.
	var atPodCreate *infrav1.PodVMVolumeClaimsStatus
	podCreates := 0
	observing := &createAnswerClient{Client: k8sClient, answer: func(obj client.Object) error {
		if _, isPod := obj.(*corev1.Pod); isPod {
			podCreates++
			atPodCreate = getInfraMachine(t, k8sClient, testMachineName).Status.VolumeClaims
		}
		return nil
	}}
	reconciler := NewMachineReconciler(observing, k8sClient, slog.New(slog.DiscardHandler))

	reconcileMachine(t, reconciler, testMachineName)

	require.Equal(t, 1, podCreates)
	want := claimRecord(t, k8sClient)
	require.NotEmpty(t, want.VarUID)
	require.NotEmpty(t, want.EtcdUID)
	require.NotEqual(t, want.VarUID, want.EtcdUID)
	require.Equal(t, want, atPodCreate)
	require.Equal(t, want, getInfraMachine(t, k8sClient, testMachineName).Status.VolumeClaims)

	// The record is written one time. The next run makes no pod and leaves
	// the record as it is.
	reconcileMachine(t, reconciler, testMachineName)
	require.Equal(t, 1, podCreates)
	require.Equal(t, want, getInfraMachine(t, k8sClient, testMachineName).Status.VolumeClaims)
}

// A pod of a machine with no record would let a guest write to claims that
// the provider still takes for empty. So a write of the record that fails
// ends the run, and the provider makes no pod.
func TestMachineReconcilerMakesNoPodWhenTheRecordOfTheClaimsFails(t *testing.T) {
	k8sClient := newFakeClient(t, machineObjects(newAllocatedInfraMachine(testMachineName, testFirstAddress))...)
	failing := &rejectingClient{Client: k8sClient, statusPatchErr: apierrors.NewInternalError(errors.New("etcd is not ready"))}
	reconciler := NewMachineReconciler(failing, k8sClient, slog.New(slog.DiscardHandler))

	_, err := reconciler.Reconcile(context.Background(), machineRequest(testMachineName))

	require.ErrorContains(t, err, "failed to update the status of PodVMMachine")
	requireGone(t, k8sClient, &corev1.Pod{}, testMachineName)
	require.Nil(t, getInfraMachine(t, k8sClient, testMachineName).Status.VolumeClaims)
	markKept(t, k8sClient, &corev1.PersistentVolumeClaim{}, varClaimName(testMachineName))
	markKept(t, k8sClient, &corev1.PersistentVolumeClaim{}, etcdClaimName(testMachineName))

	// The API server takes the write. The next run records the claims that
	// exist and makes the pod.
	failing.statusPatchErr = nil
	reconcileMachine(t, reconciler, testMachineName)

	require.Equal(t, testMachineName, getPod(t, k8sClient, testMachineName).Name)
	requireKept(t, k8sClient, &corev1.PersistentVolumeClaim{}, varClaimName(testMachineName))
	requireKept(t, k8sClient, &corev1.PersistentVolumeClaim{}, etcdClaimName(testMachineName))
	require.Equal(t, claimRecord(t, k8sClient), getInfraMachine(t, k8sClient, testMachineName).Status.VolumeClaims)
}

// A machine that was made before the provider kept the record has a pod and
// no record. It gets the record when both of its claims exist and carry its
// owner labels.
func TestMachineReconcilerRecordsTheClaimsOfAMachineWithAPodAndNoRecord(t *testing.T) {
	tests := []struct {
		name string
		// provisioned takes the machine to the state in which its node agent
		// answers. Otherwise its pod waits.
		provisioned bool
		// change changes a claim before the run.
		change     func(t *testing.T, k8sClient client.Client)
		wantRecord bool
	}{
		{name: "a provisioned machine with both claims", provisioned: true, wantRecord: true},
		{name: "a machine whose pod waits, with both claims", wantRecord: true},
		{
			name:        "a claim is gone",
			provisioned: true,
			change: func(t *testing.T, k8sClient client.Client) {
				require.NoError(t, k8sClient.Delete(context.Background(), getClaim(t, k8sClient, etcdClaimName(testMachineName))))
			},
		},
		{
			name:        "a claim belongs to something else",
			provisioned: true,
			change: func(t *testing.T, k8sClient client.Client) {
				claim := getClaim(t, k8sClient, varClaimName(testMachineName))
				claim.Labels = map[string]string{infrav1.OwnerUIDLabel: "uid-of-another-machine"}
				require.NoError(t, k8sClient.Update(context.Background(), claim))
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reconciler, k8sClient := newMachineReconcilerForTest(t, machineObjects(newInfraMachine(testMachineName))...)
			reconcileMachine(t, reconciler, testMachineName)
			if test.provisioned {
				startNodeAgent(t, k8sClient, testMachineName)
				reconcileMachine(t, reconciler, testMachineName)
			}
			forgetClaimRecord(t, k8sClient)
			if test.change != nil {
				test.change(t, k8sClient)
			}
			markKept(t, k8sClient, &corev1.Pod{}, testMachineName)

			reconcileMachine(t, reconciler, testMachineName)

			machine := getInfraMachine(t, k8sClient, testMachineName)
			if test.wantRecord {
				require.Equal(t, claimRecord(t, k8sClient), machine.Status.VolumeClaims)
			} else {
				require.Nil(t, machine.Status.VolumeClaims)
			}
			// The pod stays, and the report of the machine is the one of its
			// pod.
			requireKept(t, k8sClient, &corev1.Pod{}, testMachineName)
			if test.provisioned {
				requireReadyCondition(t, machine.Status.Conditions, metav1.ConditionTrue, infrav1.PodRunningReason)
			} else {
				requireReadyCondition(t, machine.Status.Conditions, metav1.ConditionFalse, infrav1.WaitingForPodReason)
			}
		})
	}
}

// The cache can lag behind the record. A machine that has a pod and shows no
// record in the cache can have the record in the API server, and the provider
// does not write it a second time from the claims that exist then.
func TestMachineReconcilerDoesNotRecordTheClaimsAgainWithAStaleCache(t *testing.T) {
	reconciler, cached := newMachineReconcilerForTest(t, machineObjects(newInfraMachine(testMachineName))...)
	reconcileUntilNodeAgentAnswers(t, reconciler, cached, testMachineName)

	// What the API server holds: the machine with its record, and both claims.
	recordedMachine := getInfraMachine(t, cached, testMachineName)
	recordedMachine.ResourceVersion = ""
	varClaim := getClaim(t, cached, varClaimName(testMachineName))
	varClaim.ResourceVersion = ""
	etcdClaim := getClaim(t, cached, etcdClaimName(testMachineName))
	etcdClaim.ResourceVersion = ""
	reconciler.apiReader = newFakeClient(t, recordedMachine, varClaim, etcdClaim)
	forgetClaimRecord(t, cached)

	reconcileMachine(t, reconciler, testMachineName)

	require.Nil(t, getInfraMachine(t, cached, testMachineName).Status.VolumeClaims)
}

// lostClaimAdvice is the end of each message of the reason VolumeClaimLost.
const lostClaimAdvice = ". The volume claims of a machine hold the state of its node, " +
	"so the provider makes no empty claim and no pod. Replace the node"

// The volume claims hold the state of the node. When one of them is lost, an
// empty claim in its place would start the node with no state under the name
// and the address of the machine. For etcd that is a member that comes back
// with no data. So the provider makes no claim and no pod, and it says which
// claim is lost. The machine keeps what the NVKE controller knows it by.
func TestMachineReconcilerReportsALostVolumeClaimAndMakesNoEmptyOne(t *testing.T) {
	const (
		varClaim  = "PersistentVolumeClaim test-pods/test-cp-a1b2-var"
		etcdClaim = "PersistentVolumeClaim test-pods/test-cp-a1b2-etcd"
	)
	otherUID := func(found, recorded types.UID) string {
		return fmt.Sprintf(" is not the claim of this machine: it has the UID %s, and the record of the machine has %s", found, recorded)
	}

	tests := []struct {
		name string
		// neverRan leaves the first pod of the machine waiting. Otherwise the
		// node agent answered, and the machine is provisioned.
		neverRan bool
		// lose plays the loss, before the pod of the machine is lost.
		lose func(t *testing.T, k8sClient client.Client)
		// wantLost is what the message says about each lost claim.
		wantLost func(t *testing.T, k8sClient client.Client, record *infrav1.PodVMVolumeClaimsStatus) []string
	}{
		{
			name: "the claim of /var is gone",
			lose: func(t *testing.T, k8sClient client.Client) { deleteClaim(t, k8sClient, varClaimName(testMachineName)) },
			wantLost: func(*testing.T, client.Client, *infrav1.PodVMVolumeClaimsStatus) []string {
				return []string{varClaim + " is gone"}
			},
		},
		{
			name: "the claim of etcd is gone",
			lose: func(t *testing.T, k8sClient client.Client) { deleteClaim(t, k8sClient, etcdClaimName(testMachineName)) },
			wantLost: func(*testing.T, client.Client, *infrav1.PodVMVolumeClaimsStatus) []string {
				return []string{etcdClaim + " is gone"}
			},
		},
		{
			name: "both claims are gone",
			lose: func(t *testing.T, k8sClient client.Client) {
				deleteClaim(t, k8sClient, varClaimName(testMachineName))
				deleteClaim(t, k8sClient, etcdClaimName(testMachineName))
			},
			wantLost: func(*testing.T, client.Client, *infrav1.PodVMVolumeClaimsStatus) []string {
				return []string{varClaim + " is gone", etcdClaim + " is gone"}
			},
		},
		{
			name: "another claim has the name, with the owner labels of the machine",
			lose: func(t *testing.T, k8sClient client.Client) {
				labels := getClaim(t, k8sClient, etcdClaimName(testMachineName)).Labels
				replaceClaim(t, k8sClient, etcdClaimName(testMachineName), labels)
			},
			wantLost: func(t *testing.T, k8sClient client.Client, record *infrav1.PodVMVolumeClaimsStatus) []string {
				found := getClaim(t, k8sClient, etcdClaimName(testMachineName))
				require.True(t, ownedBy(found, getInfraMachine(t, k8sClient, testMachineName)))
				return []string{etcdClaim + otherUID(found.UID, record.EtcdUID)}
			},
		},
		{
			name: "another claim has the name, with no owner label",
			lose: func(t *testing.T, k8sClient client.Client) {
				replaceClaim(t, k8sClient, varClaimName(testMachineName), nil)
			},
			wantLost: func(t *testing.T, k8sClient client.Client, record *infrav1.PodVMVolumeClaimsStatus) []string {
				return []string{varClaim + otherUID(getClaim(t, k8sClient, varClaimName(testMachineName)).UID, record.VarUID)}
			},
		},
		{
			name: "a claim is being deleted",
			lose: func(t *testing.T, k8sClient client.Client) {
				// Something holds the claim for a moment with a finalizer.
				claim := getClaim(t, k8sClient, etcdClaimName(testMachineName))
				claim.Finalizers = []string{"storage.example.com/cleanup"}
				require.NoError(t, k8sClient.Update(context.Background(), claim))
				deleteClaim(t, k8sClient, etcdClaimName(testMachineName))
				require.False(t, getClaim(t, k8sClient, etcdClaimName(testMachineName)).DeletionTimestamp.IsZero())
			},
			wantLost: func(*testing.T, client.Client, *infrav1.PodVMVolumeClaimsStatus) []string {
				return []string{etcdClaim + " is being deleted"}
			},
		},
		{
			name: "a claim lost its volume",
			lose: func(t *testing.T, k8sClient client.Client) {
				// The host cluster sets the phase Lost on a bound claim whose
				// volume is gone.
				claim := getClaim(t, k8sClient, etcdClaimName(testMachineName))
				claim.Status.Phase = corev1.ClaimLost
				require.NoError(t, k8sClient.Status().Update(context.Background(), claim))
				require.Equal(t, corev1.ClaimLost, getClaim(t, k8sClient, etcdClaimName(testMachineName)).Status.Phase)
			},
			wantLost: func(*testing.T, client.Client, *infrav1.PodVMVolumeClaimsStatus) []string {
				return []string{etcdClaim + " lost its volume"}
			},
		},
		{
			// The provider cannot see whether a guest wrote to a claim. From
			// the record on, a claim that is gone counts as lost.
			name:     "a claim is gone, and the first pod never ran",
			neverRan: true,
			lose:     func(t *testing.T, k8sClient client.Client) { deleteClaim(t, k8sClient, etcdClaimName(testMachineName)) },
			wantLost: func(*testing.T, client.Client, *infrav1.PodVMVolumeClaimsStatus) []string {
				return []string{etcdClaim + " is gone"}
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reconciler, k8sClient := newMachineReconcilerForTest(t, machineObjects(newInfraMachine(testMachineName))...)
			reconcileMachine(t, reconciler, testMachineName)
			if !test.neverRan {
				startNodeAgent(t, k8sClient, testMachineName)
				reconcileMachine(t, reconciler, testMachineName)
			}
			before := getInfraMachine(t, k8sClient, testMachineName)
			require.NotNil(t, before.Status.VolumeClaims)

			test.lose(t, k8sClient)
			claimsAfterTheLoss := claimUIDs(t, k8sClient)
			losePod(t, k8sClient)
			wantMessage := strings.Join(test.wantLost(t, k8sClient, before.Status.VolumeClaims), ", and ") + lostClaimAdvice

			// The state does not clear by itself, so each run finds the same.
			for range 2 {
				result := reconcileMachine(t, reconciler, testMachineName)
				require.Equal(t, ctrl.Result{RequeueAfter: retryAfter}, result)

				machine := getInfraMachine(t, k8sClient, testMachineName)
				condition := readyCondition(t, machine)
				require.Equal(t, metav1.ConditionFalse, condition.Status)
				require.Equal(t, infrav1.VolumeClaimLostReason, condition.Reason)
				require.Equal(t, wantMessage, condition.Message)

				// No pod and no claim is made, and no claim is changed.
				requireGone(t, k8sClient, &corev1.Pod{}, testMachineName)
				require.Equal(t, claimsAfterTheLoss, claimUIDs(t, k8sClient))

				require.Equal(t, before.Status.VolumeClaims, machine.Status.VolumeClaims)
				require.Equal(t, before.Status.Addresses, machine.Status.Addresses)
				require.Equal(t, before.Status.Address, machine.Status.Address)
				require.Equal(t, before.Spec.ProviderID, machine.Spec.ProviderID)
				require.Equal(t, before.Status.Initialization.Provisioned, machine.Status.Initialization.Provisioned)
			}
		})
	}
}

// Before the record exists, no pod of the machine was ever made, so no claim
// holds state. A claim that is gone then is made again, as each other object
// of a machine that is not complete yet.
func TestMachineReconcilerMakesAClaimAgainThatIsGoneBeforeTheRecord(t *testing.T) {
	k8sClient := newFakeClient(t, machineObjects(newInfraMachine(testMachineName))...)
	overQuota := func(obj client.Object) error {
		if obj.GetName() != etcdClaimName(testMachineName) {
			return nil
		}
		return apierrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumeclaims"}, obj.GetName(),
			errors.New("exceeded quota: storage, requested: requests.storage=8Gi"))
	}
	rejecting := &createAnswerClient{Client: k8sClient, answer: overQuota}
	reconciler := NewMachineReconciler(rejecting, k8sClient, slog.New(slog.DiscardHandler))

	// The first claim is made, the second is rejected. So the machine has no
	// record and no pod.
	reconcileMachine(t, reconciler, testMachineName)
	machine := getInfraMachine(t, k8sClient, testMachineName)
	requireReadyCondition(t, machine.Status.Conditions, metav1.ConditionFalse, infrav1.CreateRejectedReason)
	require.Nil(t, machine.Status.VolumeClaims)
	requireGone(t, k8sClient, &corev1.Pod{}, testMachineName)

	// The first claim goes, and the host cluster is put right.
	deleteClaim(t, k8sClient, varClaimName(testMachineName))
	rejecting.answer = func(client.Object) error { return nil }
	reconcileMachine(t, reconciler, testMachineName)

	machine = getInfraMachine(t, k8sClient, testMachineName)
	requireReadyCondition(t, machine.Status.Conditions, metav1.ConditionFalse, infrav1.WaitingForPodReason)
	require.Equal(t, claimRecord(t, k8sClient), machine.Status.VolumeClaims)
	require.Equal(t, testMachineName, getPod(t, k8sClient, testMachineName).Name)
}

// The cache can lag behind the record. A machine that shows no record in the
// cache can have it in the API server, and a claim of such a machine that is
// gone is lost state. The record of the API server decides, so the provider
// makes no empty claim from a stale view.
func TestMachineReconcilerMakesNoClaimWithAStaleCacheOfTheRecord(t *testing.T) {
	reconciler, cached := newMachineReconcilerForTest(t, machineObjects(newInfraMachine(testMachineName))...)
	reconcileMachine(t, reconciler, testMachineName)

	// What the API server holds: the machine with its record, the claim of
	// /var and the copy of the bootstrap Secret. The claim of etcd and the pod
	// are gone.
	recordedMachine := getInfraMachine(t, cached, testMachineName)
	require.NotNil(t, recordedMachine.Status.VolumeClaims)
	recordedMachine.ResourceVersion = ""
	varClaim := getClaim(t, cached, varClaimName(testMachineName))
	varClaim.ResourceVersion = ""
	secretCopy := &corev1.Secret{}
	objectInPodNamespace(t, cached, secretCopy, bootstrapSecretName(testMachineName))
	secretCopy.ResourceVersion = ""
	reconciler.apiReader = newFakeClient(t, recordedMachine, varClaim, secretCopy)

	// What the cache shows: the machine from before the record.
	forgetClaimRecord(t, cached)
	deleteClaim(t, cached, etcdClaimName(testMachineName))
	losePod(t, cached)

	result := reconcileMachine(t, reconciler, testMachineName)

	require.Equal(t, ctrl.Result{RequeueAfter: retryAfter}, result)
	requireReadyCondition(t, getInfraMachine(t, cached, testMachineName).Status.Conditions,
		metav1.ConditionFalse, infrav1.VolumeClaimLostReason)
	requireGone(t, cached, &corev1.PersistentVolumeClaim{}, etcdClaimName(testMachineName))
	requireGone(t, cached, &corev1.Pod{}, testMachineName)
}

// A provisioned machine with no record was made before the provider kept the
// record. Its node agent answered, so its claims hold state. The provisioned
// flag counts as the record for it, and it gets the record when its pod and
// both of its claims exist.
func TestMachineReconcilerTakesTheProvisionedFlagForTheRecord(t *testing.T) {
	t.Run("the pod and both claims exist: the record is written", func(t *testing.T) {
		reconciler, k8sClient := newMachineReconcilerForTest(t, machineObjects(newInfraMachine(testMachineName))...)
		reconcileUntilNodeAgentAnswers(t, reconciler, k8sClient, testMachineName)
		forgetClaimRecord(t, k8sClient)
		markKept(t, k8sClient, &corev1.Pod{}, testMachineName)

		reconcileMachine(t, reconciler, testMachineName)

		machine := getInfraMachine(t, k8sClient, testMachineName)
		require.Equal(t, claimRecord(t, k8sClient), machine.Status.VolumeClaims)
		requireKept(t, k8sClient, &corev1.Pod{}, testMachineName)
		requireReadyCondition(t, machine.Status.Conditions, metav1.ConditionTrue, infrav1.PodRunningReason)
	})

	t.Run("no pod and both claims: the pod is made, then the record is written", func(t *testing.T) {
		reconciler, k8sClient := newMachineReconcilerForTest(t, machineObjects(newInfraMachine(testMachineName))...)
		reconcileUntilNodeAgentAnswers(t, reconciler, k8sClient, testMachineName)
		forgetClaimRecord(t, k8sClient)
		claims := claimUIDs(t, k8sClient)
		losePod(t, k8sClient)

		// The claims are the ones from before, so the pod comes back.
		require.Equal(t, ctrl.Result{}, reconcileMachine(t, reconciler, testMachineName))
		require.Equal(t, testMachineName, getPod(t, k8sClient, testMachineName).Name)
		require.Equal(t, claims, claimUIDs(t, k8sClient))
		machine := getInfraMachine(t, k8sClient, testMachineName)
		require.Nil(t, machine.Status.VolumeClaims)
		requireReadyCondition(t, machine.Status.Conditions, metav1.ConditionFalse, infrav1.WaitingForPodReason)

		// The pod and both claims exist now.
		reconcileMachine(t, reconciler, testMachineName)
		require.Equal(t, claimRecord(t, k8sClient), getInfraMachine(t, k8sClient, testMachineName).Status.VolumeClaims)
		require.Equal(t, claims, claimUIDs(t, k8sClient))
	})

	t.Run("no pod and a claim gone: the claim is lost, and none is made", func(t *testing.T) {
		reconciler, k8sClient := newMachineReconcilerForTest(t, machineObjects(newInfraMachine(testMachineName))...)
		reconcileUntilNodeAgentAnswers(t, reconciler, k8sClient, testMachineName)
		forgetClaimRecord(t, k8sClient)
		deleteClaim(t, k8sClient, etcdClaimName(testMachineName))
		claims := claimUIDs(t, k8sClient)
		losePod(t, k8sClient)

		require.Equal(t, ctrl.Result{RequeueAfter: retryAfter}, reconcileMachine(t, reconciler, testMachineName))

		machine := getInfraMachine(t, k8sClient, testMachineName)
		condition := readyCondition(t, machine)
		require.Equal(t, infrav1.VolumeClaimLostReason, condition.Reason)
		require.Equal(t, "PersistentVolumeClaim test-pods/test-cp-a1b2-etcd is gone"+lostClaimAdvice, condition.Message)
		require.Nil(t, machine.Status.VolumeClaims)
		require.Equal(t, claims, claimUIDs(t, k8sClient))
		requireGone(t, k8sClient, &corev1.Pod{}, testMachineName)
		require.True(t, *machine.Status.Initialization.Provisioned)
	})

	// With no record the owner labels say whose a claim is, as they do before
	// the record exists.
	t.Run("no pod and a claim of another owner: the conflict is reported", func(t *testing.T) {
		reconciler, k8sClient := newMachineReconcilerForTest(t, machineObjects(newInfraMachine(testMachineName))...)
		reconcileUntilNodeAgentAnswers(t, reconciler, k8sClient, testMachineName)
		forgetClaimRecord(t, k8sClient)
		replaceClaim(t, k8sClient, varClaimName(testMachineName), nil)
		claims := claimUIDs(t, k8sClient)
		losePod(t, k8sClient)

		require.Equal(t, ctrl.Result{RequeueAfter: retryAfter}, reconcileMachine(t, reconciler, testMachineName))

		requireReadyCondition(t, getInfraMachine(t, k8sClient, testMachineName).Status.Conditions,
			metav1.ConditionFalse, infrav1.ResourceConflictReason)
		require.Equal(t, claims, claimUIDs(t, k8sClient))
		requireGone(t, k8sClient, &corev1.Pod{}, testMachineName)
	})
}

// A caller can move a Machine whose pod finds no node to another failure
// domain. The provider then deletes the pod and makes it again, and it keeps
// the two claims. So the record of the claims does not stop the move: the
// claims are the recorded ones, and the pod comes up in the new failure
// domain.
func TestMachineReconcilerMovesAWaitingMachineThatHasTheRecord(t *testing.T) {
	const otherFailureDomain = "host-1"
	reconciler, k8sClient := newMachineReconcilerInFailureDomain(t, testFailureDomain)
	reconcileMachine(t, reconciler, testMachineName)
	setPodScheduled(t, k8sClient, testMachineName, corev1.ConditionFalse, corev1.PodReasonUnschedulable, testSchedulerText)
	reconcileMachine(t, reconciler, testMachineName)

	waiting := getInfraMachine(t, k8sClient, testMachineName)
	requireReadyCondition(t, waiting.Status.Conditions, metav1.ConditionFalse, infrav1.FailureDomainUnavailableReason)
	record := waiting.Status.VolumeClaims
	require.Equal(t, claimRecord(t, k8sClient), record)
	claims := claimUIDs(t, k8sClient)

	// The caller moves the Machine. The provider deletes the pod that waits,
	// and no claim.
	setMachineFailureDomain(t, k8sClient, testMachineName, otherFailureDomain)
	reconcileMachine(t, reconciler, testMachineName)
	requireGone(t, k8sClient, &corev1.Pod{}, testMachineName)
	require.Equal(t, claims, claimUIDs(t, k8sClient))

	// The next run makes the pod for the new failure domain, on the claims
	// of the record.
	require.Equal(t, ctrl.Result{}, reconcileMachine(t, reconciler, testMachineName))
	require.Equal(t, otherFailureDomain, podFailureDomain(getPod(t, k8sClient, testMachineName)))
	moved := getInfraMachine(t, k8sClient, testMachineName)
	requireReadyCondition(t, moved.Status.Conditions, metav1.ConditionFalse, infrav1.WaitingForPodReason)
	require.Equal(t, record, moved.Status.VolumeClaims)
	require.Equal(t, claims, claimUIDs(t, k8sClient))

	// The pod gets a node there, and the node comes up.
	bindPod(t, k8sClient, testMachineName, otherFailureDomain)
	startNodeAgent(t, k8sClient, testMachineName)
	reconcileMachine(t, reconciler, testMachineName)

	up := getInfraMachine(t, k8sClient, testMachineName)
	requireReadyCondition(t, up.Status.Conditions, metav1.ConditionTrue, infrav1.PodRunningReason)
	require.True(t, *up.Status.Initialization.Provisioned)
	require.Equal(t, otherFailureDomain, up.Status.FailureDomain)
	require.Equal(t, record, up.Status.VolumeClaims)
	require.Equal(t, claims, claimUIDs(t, k8sClient))
}

// recordDroppingClient plays an API server whose PodVMMachine CRD is older
// than the provider and does not have status.volumeClaims. Such a server takes
// a status write of a machine, keeps each field but that one, and reports no
// error.
type recordDroppingClient struct {
	client.Client
}

func (c *recordDroppingClient) Status() client.SubResourceWriter {
	return &recordDroppingStatusWriter{SubResourceWriter: c.Client.Status()}
}

type recordDroppingStatusWriter struct {
	client.SubResourceWriter
}

func (w *recordDroppingStatusWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	machine, isMachine := obj.(*infrav1.PodVMMachine)
	if !isMachine {
		return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
	}
	// The object of the caller still shows the record that it sent.
	sent := machine.Status.VolumeClaims
	machine.Status.VolumeClaims = nil
	err := w.SubResourceWriter.Patch(ctx, machine, patch, opts...)
	machine.Status.VolumeClaims = sent
	return err
}

// crdOutdatedMessage is the message of the reason CRDOutdated.
const crdOutdatedMessage = "The API server did not keep status.volumeClaims of this PodVMMachine: " +
	"the PodVMMachine CRD of the host cluster does not have the field. " +
	"The provider makes no pod for a machine with no record of its volume claims. " +
	"Apply the manifests of the provider again"

// An API server with an older PodVMMachine CRD accepts the write of the record
// and drops it, with no error. A pod would then run with no record, and a
// claim of it that is gone would be made again, empty. So the provider reads
// the record back, makes no pod when it is not there, and names the cause.
func TestMachineReconcilerMakesNoPodWhenTheAPIServerDoesNotKeepTheRecord(t *testing.T) {
	k8sClient := newFakeClient(t, machineObjects(newInfraMachine(testMachineName))...)
	reconciler := NewMachineReconciler(&recordDroppingClient{Client: k8sClient}, k8sClient, slog.New(slog.DiscardHandler))

	// The state stays until the CRD is put right, so each run finds the same.
	for range 2 {
		result := reconcileMachine(t, reconciler, testMachineName)
		require.Equal(t, ctrl.Result{RequeueAfter: retryAfter}, result)

		machine := getInfraMachine(t, k8sClient, testMachineName)
		condition := readyCondition(t, machine)
		require.Equal(t, metav1.ConditionFalse, condition.Status)
		require.Equal(t, infrav1.CRDOutdatedReason, condition.Reason)
		require.Equal(t, crdOutdatedMessage, condition.Message)
		require.Nil(t, machine.Status.VolumeClaims)
		requireGone(t, k8sClient, &corev1.Pod{}, testMachineName)
	}
	claims := claimUIDs(t, k8sClient)
	require.Len(t, claims, 2)

	// The manifests of the provider are applied again, so the API server
	// keeps the field. The next run records the claims that exist and makes
	// the pod.
	reconciler.client = k8sClient
	require.Equal(t, ctrl.Result{}, reconcileMachine(t, reconciler, testMachineName))

	machine := getInfraMachine(t, k8sClient, testMachineName)
	requireReadyCondition(t, machine.Status.Conditions, metav1.ConditionFalse, infrav1.WaitingForPodReason)
	require.Equal(t, claimRecord(t, k8sClient), machine.Status.VolumeClaims)
	require.Equal(t, claims, claimUIDs(t, k8sClient))
	require.Equal(t, testMachineName, getPod(t, k8sClient, testMachineName).Name)
}

// A machine that has a pod and no record gets the record in each run. With an
// older PodVMMachine CRD that write is dropped too. The pod of the machine
// exists, so the run goes on: the report is the one of the pod, and the log
// has a warning that names the cause.
func TestMachineReconcilerReportsThePodOfAMachineWhoseRecordIsNotKept(t *testing.T) {
	reconciler, k8sClient := newMachineReconcilerForTest(t, machineObjects(newInfraMachine(testMachineName))...)
	reconcileUntilNodeAgentAnswers(t, reconciler, k8sClient, testMachineName)
	forgetClaimRecord(t, k8sClient)
	markKept(t, k8sClient, &corev1.Pod{}, testMachineName)

	logs := &recordingHandler{}
	reconciler.client = &recordDroppingClient{Client: k8sClient}
	reconciler.logger = slog.New(logs)

	reconcileMachine(t, reconciler, testMachineName)

	machine := getInfraMachine(t, k8sClient, testMachineName)
	requireReadyCondition(t, machine.Status.Conditions, metav1.ConditionTrue, infrav1.PodRunningReason)
	require.Nil(t, machine.Status.VolumeClaims)
	requireKept(t, k8sClient, &corev1.Pod{}, testMachineName)
	require.Equal(t, 1, logs.count(slog.LevelWarn, "Machine has a pod and no record of its volume claims"))
}
