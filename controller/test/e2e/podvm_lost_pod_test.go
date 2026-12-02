// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/nvke"
)

// podvmLostPodTimeout is the time for a new pod to run and for its node to be
// Ready again. It took 66 to 75 seconds in the runs of scenario 3 of
// controller/hack/podvm-kind.
const podvmLostPodTimeout = 10 * time.Minute

// validatePodVMLostPod deletes the pod of one control plane node on the
// management cluster and checks that the pod VM provider makes it again with
// no request to NVKE: a new pod with the same name on the same host node,
// and the same node of the cluster, with its name, its address and its ID in
// NVKE, after a new boot. The node keeps its state on its two volumes, so
// NVKE must not replace it.
func validatePodVMLostPod(test *tenantTest) {
	It("makes a lost control plane pod again and keeps its node", func(ctx context.Context) {
		Expect(test.spec.Backend).To(Equal(nvke.BackendPodVM), "the lost pod spec is for a cluster whose control plane nodes are pods")
		podNamespace := expectSucceed(podvmPodNamespaceOf(ctx, test))
		pods := expectSucceed(podvmControlPlanePods(ctx, test, podNamespace))
		Expect(pods).NotTo(BeEmpty(), "the cluster should have control plane pods")
		lost := pods[0]
		key := client.ObjectKeyFromObject(&lost)

		tenantClient := expectSucceed(test.tenantClients.GetClient(ctx, test.cluster.Name))
		var before corev1.Node
		Expect(tenantClient.Get(ctx, client.ObjectKey{Name: lost.Name}, &before)).To(Succeed(), "the node of pod %s should be in the cluster", lost.Name)
		Expect(before.Status.NodeInfo.BootID).NotTo(BeEmpty())
		nodesBefore := controlPlaneNodeIDs(expectSucceed(test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true)))
		Expect(nodesBefore).To(HaveKey(lost.Name), "NVKE should list the node of pod %s", lost.Name)

		By(fmt.Sprintf("Deleting control plane pod %s on host node %s", lost.Name, lost.Spec.NodeName))
		Expect(test.k8sClient.Delete(ctx, &lost)).To(Succeed(), "delete the pod")

		By("Waiting for the provider to make the pod again")
		var remade corev1.Pod
		Eventually(func(g Gomega, ctx context.Context) {
			g.Expect(test.k8sClient.Get(ctx, key, &remade)).To(Succeed())
			g.Expect(remade.UID).NotTo(Equal(lost.UID), "the pod that was deleted is still there")
			g.Expect(remade.Status.Phase).To(Equal(corev1.PodRunning))
		}).WithContext(ctx).WithTimeout(podvmLostPodTimeout).WithPolling(2*time.Second).
			Should(Succeed(), "a new pod %s should run", lost.Name)
		Expect(remade.Spec.NodeName).To(Equal(lost.Spec.NodeName), "the new pod should run on the host node of the lost pod, which has its volumes")

		By("Waiting for the node to be Ready again after a new boot")
		var after corev1.Node
		Eventually(func(g Gomega, ctx context.Context) {
			g.Expect(tenantClient.Get(ctx, client.ObjectKey{Name: lost.Name}, &after)).To(Succeed())
			g.Expect(after.Status.NodeInfo.BootID).NotTo(Equal(before.Status.NodeInfo.BootID), "the node has not booted again")
			g.Expect(nodeConditionStatus(&after, corev1.NodeReady)).To(Equal(corev1.ConditionTrue))
		}).WithContext(ctx).WithTimeout(podvmLostPodTimeout).WithPolling(2*time.Second).
			Should(Succeed(), "node %s should be Ready with another boot ID", lost.Name)
		Expect(after.UID).To(Equal(before.UID), "the cluster should keep the node object of %s", lost.Name)
		Expect(nodeAddresses(&after, corev1.NodeInternalIP)).To(Equal(nodeAddresses(&before, corev1.NodeInternalIP)), "the node should keep its address")

		By("Verifying NVKE kept the node and reports it ready")
		Eventually(func(g Gomega, ctx context.Context) {
			nodes, err := test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(controlPlaneNodeIDs(nodes)).To(Equal(nodesBefore), "NVKE should have the control plane nodes that it had before, each with its ID")
			for _, node := range nodes {
				g.Expect(node.Conditions.KubernetesReady.Status).To(Equal(api.ConditionStatusTrue), "node %s should be KubernetesReady", node.Name)
			}
		}).WithContext(ctx).WithTimeout(podvmLostPodTimeout).WithPolling(test.timeouts.Poll).
			Should(Succeed(), "NVKE should report each control plane node ready again")

		validateOVNLifecycleTraffic(ctx, test, "lost control plane pod", lost.Name)
	}, Label("lifecycle"), NodeTimeout(45*time.Minute))
}

// controlPlaneNodeIDs maps the name of each node to its ID in NVKE.
func controlPlaneNodeIDs(nodes []api.Node) map[string]openapi_types.UUID {
	ids := make(map[string]openapi_types.UUID, len(nodes))
	for _, node := range nodes {
		ids[node.Name] = node.ID
	}
	return ids
}

func nodeConditionStatus(node *corev1.Node, conditionType corev1.NodeConditionType) corev1.ConditionStatus {
	for _, condition := range node.Status.Conditions {
		if condition.Type == conditionType {
			return condition.Status
		}
	}
	return corev1.ConditionUnknown
}

func nodeAddresses(node *corev1.Node, addressType corev1.NodeAddressType) []string {
	var addresses []string
	for _, address := range node.Status.Addresses {
		if address.Type == addressType {
			addresses = append(addresses, address.Address)
		}
	}
	return addresses
}
