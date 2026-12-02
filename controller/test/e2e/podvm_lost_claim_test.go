// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/mgmtns"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/nvke"
)

const (
	// podvmVolumeClaimLostReason is the reason that the pod VM provider gives
	// a machine that needs a new pod and has lost a volume claim.
	podvmVolumeClaimLostReason = "VolumeClaimLost"
	// podvmNoEmptyClaimTime is how long the spec looks for a volume claim or
	// a pod that the provider must not make.
	podvmNoEmptyClaimTime = time.Minute
)

// validatePodVMLostVolumeClaim deletes the etcd volume claim and the pod of
// one control plane node on the management cluster. The two volume claims of
// a machine hold the state of its node, so the pod VM provider must not make
// an empty claim and a pod on it: that node would have the name and the
// address of the lost one and none of its state. The provider reports the
// machine as not ready with the reason VolumeClaimLost, and the way out is a
// new machine. So the spec then deletes the node through NVKE and waits for
// the control plane to be whole again, with nothing of the lost machine left.
func validatePodVMLostVolumeClaim(test *tenantTest) {
	It("makes no empty volume claim for a control plane node that lost one, and NVKE replaces the node", func(ctx context.Context) {
		Expect(test.spec.Backend).To(Equal(nvke.BackendPodVM), "the lost volume claim spec is for a cluster whose control plane nodes are pods")
		podNamespace := expectSucceed(podvmPodNamespaceOf(ctx, test))
		pods := expectSucceed(podvmControlPlanePods(ctx, test, podNamespace))
		desired := len(pods)
		Expect(desired).To(BeNumerically(">=", 3), "the replace of a control plane node needs a quorum without it")
		lost := pods[desired-1]
		podKey := client.ObjectKeyFromObject(&lost)
		etcdKey := client.ObjectKey{Namespace: podNamespace, Name: lost.Name + "-etcd"}
		varKey := client.ObjectKey{Namespace: podNamespace, Name: lost.Name + "-var"}

		var etcdClaim, varClaim corev1.PersistentVolumeClaim
		Expect(test.k8sClient.Get(ctx, etcdKey, &etcdClaim)).To(Succeed(), "the etcd volume claim of %s", lost.Name)
		Expect(test.k8sClient.Get(ctx, varKey, &varClaim)).To(Succeed(), "the /var volume claim of %s", lost.Name)

		By("Reading the record that the provider keeps of the two volume claims")
		machine := expectSucceed(podvmMachineOf(ctx, test, lost.Name))
		recordedVar, recordedEtcd := podvmClaimRecordOf(machine)
		Expect(recordedVar).To(Equal(string(varClaim.UID)), "the record of %s should have the UID of its /var volume claim", lost.Name)
		Expect(recordedEtcd).To(Equal(string(etcdClaim.UID)), "the record of %s should have the UID of its etcd volume claim", lost.Name)

		nodes := expectSucceed(test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true))
		nodesBefore := controlPlaneNodeIDs(nodes)
		Expect(nodesBefore).To(HaveKey(lost.Name), "NVKE should list the node of pod %s", lost.Name)
		lostID := nodesBefore[lost.Name]

		By(fmt.Sprintf("Deleting the etcd volume claim and the pod of control plane node %s", lost.Name))
		Expect(test.k8sClient.Delete(ctx, &etcdClaim)).To(Succeed(), "delete the etcd volume claim")
		Expect(test.k8sClient.Delete(ctx, &lost)).To(Succeed(), "delete the pod")

		By("Waiting for the provider to report the lost volume claim")
		Eventually(func(g Gomega, ctx context.Context) {
			machine, err := podvmMachineOf(ctx, test, lost.Name)
			g.Expect(err).NotTo(HaveOccurred())
			status, reason, message := conditionOf(machine, "Ready")
			g.Expect(status).To(Equal("False"), "the Ready condition of the PodVMMachine")
			g.Expect(reason).To(Equal(podvmVolumeClaimLostReason), "the reason of the PodVMMachine: %s", message)
			g.Expect(message).To(ContainSubstring(etcdKey.Name), "the message should name the lost volume claim")

			owner := &unstructured.Unstructured{}
			owner.SetGroupVersionKind(clusterAPIGroupVersion.WithKind("Machine"))
			g.Expect(test.k8sClient.Get(ctx, client.ObjectKey{Namespace: mgmtns.Namespace(), Name: lost.Name}, owner)).To(Succeed())
			status, reason, _ = conditionOf(owner, "InfrastructureReady")
			g.Expect(status).To(Equal("False"), "the InfrastructureReady condition of the Machine")
			g.Expect(reason).To(Equal(podvmVolumeClaimLostReason), "the reason of the Machine")
		}).WithContext(ctx).WithTimeout(podvmLostPodTimeout).WithPolling(2*time.Second).
			Should(Succeed(), "machine %s should be not ready with the reason %s", lost.Name, podvmVolumeClaimLostReason)

		By("Waiting until the pod and the volume claim are gone")
		Eventually(func(g Gomega, ctx context.Context) {
			g.Expect(apierrors.IsNotFound(test.k8sClient.Get(ctx, podKey, &corev1.Pod{}))).To(BeTrue(), "the pod is still there")
			g.Expect(apierrors.IsNotFound(test.k8sClient.Get(ctx, etcdKey, &corev1.PersistentVolumeClaim{}))).To(BeTrue(), "the etcd volume claim is still there")
		}).WithContext(ctx).WithTimeout(podvmLostPodTimeout).WithPolling(2*time.Second).
			Should(Succeed(), "the pod and the etcd volume claim of %s should go", lost.Name)

		By("Verifying the provider makes no empty volume claim and no pod")
		Consistently(func(g Gomega, ctx context.Context) {
			g.Expect(apierrors.IsNotFound(test.k8sClient.Get(ctx, podKey, &corev1.Pod{}))).To(BeTrue(), "the provider made a pod")
			g.Expect(apierrors.IsNotFound(test.k8sClient.Get(ctx, etcdKey, &corev1.PersistentVolumeClaim{}))).To(BeTrue(), "the provider made an etcd volume claim")
		}).WithContext(ctx).WithTimeout(podvmNoEmptyClaimTime).WithPolling(5*time.Second).
			Should(Succeed(), "machine %s must not get a pod on an empty volume", lost.Name)
		var keptVar corev1.PersistentVolumeClaim
		Expect(test.k8sClient.Get(ctx, varKey, &keptVar)).To(Succeed(), "the /var volume claim of %s", lost.Name)
		Expect(keptVar.UID).To(Equal(varClaim.UID), "the provider should keep the /var volume claim that is not lost")

		// With the pod gone the node agent of the node does not answer.
		// forceUnreachable lets the teardown of the node go on when its
		// graceful shutdown fails.
		By("Deleting the node through NVKE")
		Eventually(func(ctx context.Context) error {
			return test.nvke.DeleteNode(ctx, lostID, nvke.WithForceUnreachable())
		}).WithContext(ctx).WithTimeout(10*time.Minute).WithPolling(10*time.Second).
			Should(Succeed(), "NVKE should accept the delete of a control plane node that it sees as not ready")

		By("Waiting for NVKE to replace the node")
		Eventually(func(ctx context.Context) error {
			state, err := test.nvke.ControlPlaneDeleteStateAt(ctx, test.cluster.ID)
			if err != nil {
				return err
			}
			if _, present := state.NodeIDs[lostID]; present {
				return fmt.Errorf("control plane node %s (%s) is still present", lostID, lost.Name)
			}
			if state.InFlight() {
				return fmt.Errorf("a control plane delete is still in flight: %d deleting, %d requested", state.Deleting, state.DeleteRequested)
			}
			if len(state.JoinedNodeIDs) != desired || state.ReadyNodeCount != desired {
				return fmt.Errorf("the control plane has %d joined and %d ready nodes; want %d", len(state.JoinedNodeIDs), state.ReadyNodeCount, desired)
			}
			return nil
		}).WithContext(ctx).WithTimeout(test.timeouts.Provision).WithPolling(10*time.Second).
			Should(Succeed(), "the control plane should be back at %d ready nodes without %s", desired, lost.Name)
		assertControlPlaneNodesReadyInTenant(ctx, test, desired)

		By("Verifying nothing of the lost machine is left, and the new machine has a record of its own")
		Eventually(func(g Gomega, ctx context.Context) {
			_, err := podvmMachineOf(ctx, test, lost.Name)
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "the PodVMMachine of the lost node is still there: %v", err)
			left, err := podvmObjectsOf(ctx, test, podNamespace, lost.Name)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(left).To(BeEmpty(), "objects of the lost machine in %s", podNamespace)
		}).WithContext(ctx).WithTimeout(test.timeouts.Delete).WithPolling(5*time.Second).
			Should(Succeed(), "the delete should remove each object of machine %s", lost.Name)
		pods = expectSucceed(podvmControlPlanePods(ctx, test, podNamespace))
		Expect(pods).To(HaveLen(desired), "the cluster should have %d control plane pods again", desired)
		replacements := 0
		for _, pod := range pods {
			if _, existed := nodesBefore[pod.Name]; existed {
				continue
			}
			replacements++
			machine := expectSucceed(podvmMachineOf(ctx, test, pod.Name))
			newVar, newEtcd := podvmClaimRecordOf(machine)
			Expect(newVar).NotTo(BeEmpty(), "the new machine %s should have a record of its /var volume claim", pod.Name)
			Expect(newEtcd).NotTo(BeEmpty(), "the new machine %s should have a record of its etcd volume claim", pod.Name)
			Expect(newVar).NotTo(BeElementOf(recordedVar, recordedEtcd), "the new machine %s must not have a volume claim of the lost one", pod.Name)
			Expect(newEtcd).NotTo(BeElementOf(recordedVar, recordedEtcd), "the new machine %s must not have a volume claim of the lost one", pod.Name)
		}
		Expect(replacements).To(Equal(1), "one new control plane machine should take the place of %s", lost.Name)
	}, Label("cp-controller", "cp-delete"), NodeTimeout(45*time.Minute))
}

// podvmMachineOf reads the PodVMMachine with the name of a control plane node.
func podvmMachineOf(ctx context.Context, test *tenantTest, name string) (*unstructured.Unstructured, error) {
	machine := &unstructured.Unstructured{}
	machine.SetGroupVersionKind(podvmInfrastructureGroupVersion.WithKind("PodVMMachine"))
	if err := test.k8sClient.Get(ctx, client.ObjectKey{Namespace: mgmtns.Namespace(), Name: name}, machine); err != nil {
		return nil, fmt.Errorf("getting PodVMMachine %s: %w", name, err)
	}
	return machine, nil
}

// podvmClaimRecordOf returns the UIDs of the /var and of the etcd volume
// claim that the provider recorded for a machine, each empty when the
// machine has no record.
func podvmClaimRecordOf(machine *unstructured.Unstructured) (string, string) {
	varUID, _, _ := unstructured.NestedString(machine.Object, "status", "volumeClaims", "varUID")
	etcdUID, _, _ := unstructured.NestedString(machine.Object, "status", "volumeClaims", "etcdUID")
	return varUID, etcdUID
}

// conditionOf returns the status, the reason and the message of one condition
// of an object, each empty when the object does not have the condition.
func conditionOf(object *unstructured.Unstructured, conditionType string) (string, string, string) {
	conditions, _, _ := unstructured.NestedSlice(object.Object, "status", "conditions")
	for _, item := range conditions {
		condition, ok := item.(map[string]any)
		if !ok || condition["type"] != conditionType {
			continue
		}
		status, _ := condition["status"].(string)
		reason, _ := condition["reason"].(string)
		message, _ := condition["message"].(string)
		return status, reason, message
	}
	return "", "", ""
}

// podvmObjectsOf names the pods, the volume claims and the Secrets of the pod
// namespace that the provider made for one machine: each has the name of the
// machine, alone or with a suffix.
func podvmObjectsOf(ctx context.Context, test *tenantTest, podNamespace, machine string) ([]string, error) {
	var left []string
	ours := func(name string) bool { return name == machine || strings.HasPrefix(name, machine+"-") }
	var pods corev1.PodList
	if err := test.k8sClient.List(ctx, &pods, client.InNamespace(podNamespace)); err != nil {
		return nil, fmt.Errorf("listing the pods in %s: %w", podNamespace, err)
	}
	for _, pod := range pods.Items {
		if ours(pod.Name) {
			left = append(left, "pod/"+pod.Name)
		}
	}
	var claims corev1.PersistentVolumeClaimList
	if err := test.k8sClient.List(ctx, &claims, client.InNamespace(podNamespace)); err != nil {
		return nil, fmt.Errorf("listing the volume claims in %s: %w", podNamespace, err)
	}
	for _, claim := range claims.Items {
		if ours(claim.Name) {
			left = append(left, "persistentvolumeclaim/"+claim.Name)
		}
	}
	var secrets corev1.SecretList
	if err := test.k8sClient.List(ctx, &secrets, client.InNamespace(podNamespace)); err != nil {
		return nil, fmt.Errorf("listing the Secrets in %s: %w", podNamespace, err)
	}
	for _, secret := range secrets.Items {
		if ours(secret.Name) {
			left = append(left, "secret/"+secret.Name)
		}
	}
	return left, nil
}
