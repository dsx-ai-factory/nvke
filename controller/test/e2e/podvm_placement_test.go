// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/mgmtns"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/nvke"
)

const (
	// The label of Cluster API with the name of the cluster. The pod VM
	// provider puts it on each pod, volume claim and Service that it makes
	// for a cluster, and Cluster API puts it on the objects of the provider.
	podvmClusterNameLabel = "cluster.x-k8s.io/cluster-name"
	// The provider names the Service of the control plane endpoint after the
	// cluster, with this suffix.
	podvmControlPlaneServiceSuffix = "-control-plane"
)

// The suite does not import the types of the pod VM provider or of Cluster
// API, so it reads their objects as unstructured objects, as the failure
// domain specs of CAPD do.
var (
	podvmInfrastructureGroupVersion = schema.GroupVersion{Group: "infrastructure.cluster.x-k8s.io", Version: "v1alpha1"}
	clusterAPIGroupVersion          = schema.GroupVersion{Group: "cluster.x-k8s.io", Version: "v1beta2"}
)

// podvmPodNamespaceOf reads from the PodVMCluster of the cluster under test
// the namespace of the management cluster that has its control plane pods,
// their volume claims and the Service of the endpoint.
func podvmPodNamespaceOf(ctx context.Context, test *tenantTest) (string, error) {
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(podvmInfrastructureGroupVersion.WithKind("PodVMCluster"))
	if err := test.k8sClient.Get(ctx, client.ObjectKey{Namespace: mgmtns.Namespace(), Name: test.cluster.Name}, cluster); err != nil {
		return "", fmt.Errorf("getting the PodVMCluster: %w", err)
	}
	namespace, _, err := unstructured.NestedString(cluster.Object, "spec", "podNamespace")
	if err != nil {
		return "", fmt.Errorf("reading the pod namespace of the PodVMCluster: %w", err)
	}
	if namespace == "" {
		return "", errors.New("the PodVMCluster names no pod namespace")
	}
	return namespace, nil
}

// podvmControlPlanePods lists the pods of the control plane nodes of the
// cluster under test, in the order of their names.
func podvmControlPlanePods(ctx context.Context, test *tenantTest, podNamespace string) ([]corev1.Pod, error) {
	var pods corev1.PodList
	err := test.k8sClient.List(ctx, &pods, client.InNamespace(podNamespace), client.MatchingLabels{podvmClusterNameLabel: test.cluster.Name})
	if err != nil {
		return nil, fmt.Errorf("listing the control plane pods in %s: %w", podNamespace, err)
	}
	slices.SortFunc(pods.Items, func(a, b corev1.Pod) int { return cmp.Compare(a.Name, b.Name) })
	return pods.Items, nil
}

// controlPlaneFailureDomainsOf returns the names of the failure domains that
// the Cluster of Cluster API publishes for control plane nodes.
func controlPlaneFailureDomainsOf(ctx context.Context, test *tenantTest) ([]string, error) {
	cluster := &unstructured.Unstructured{}
	cluster.SetGroupVersionKind(clusterAPIGroupVersion.WithKind("Cluster"))
	if err := test.k8sClient.Get(ctx, client.ObjectKey{Namespace: mgmtns.Namespace(), Name: test.cluster.Name}, cluster); err != nil {
		return nil, fmt.Errorf("getting the Cluster of Cluster API: %w", err)
	}
	published, _, err := unstructured.NestedSlice(cluster.Object, "status", "failureDomains")
	if err != nil {
		return nil, fmt.Errorf("reading the failure domains of the Cluster: %w", err)
	}
	var names []string
	for _, item := range published {
		domain, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("the Cluster publishes a failure domain of the form %T", item)
		}
		name, _ := domain["name"].(string)
		if controlPlane, _ := domain["controlPlane"].(bool); controlPlane && name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// machineFailureDomainsOf maps the name of each Machine of the cluster under
// test to the failure domain that the Machine names.
func machineFailureDomainsOf(ctx context.Context, test *tenantTest) (map[string]string, error) {
	machines := &unstructured.UnstructuredList{}
	machines.SetGroupVersionKind(clusterAPIGroupVersion.WithKind("MachineList"))
	err := test.k8sClient.List(ctx, machines, client.InNamespace(mgmtns.Namespace()), client.MatchingLabels{podvmClusterNameLabel: test.cluster.Name})
	if err != nil {
		return nil, fmt.Errorf("listing the Machines of Cluster API: %w", err)
	}
	domains := make(map[string]string, len(machines.Items))
	for _, machine := range machines.Items {
		domain, _, err := unstructured.NestedString(machine.Object, "spec", "failureDomain")
		if err != nil {
			return nil, fmt.Errorf("reading the failure domain of Machine %s: %w", machine.GetName(), err)
		}
		domains[machine.GetName()] = domain
	}
	return domains, nil
}

// validatePodVMPlacementPostCreate checks what the pod VM provider made on
// the management cluster for the control plane of a new cluster. The Service
// has the endpoint that the cluster was created with. Each control plane
// node is a pod with the name of the node. And the nodes are spread: no two
// of them share a failure domain or a host node, as long as the host cluster
// has a failure domain for each.
//
// The readiness spec passes when one host node has all control plane pods.
// The loss of that host node then costs the quorum of etcd, and no other
// spec sees it.
func validatePodVMPlacementPostCreate(test *tenantTest) {
	It("has the control plane Service on its endpoint and the control plane pods spread over the host nodes", func(ctx context.Context) {
		Expect(test.spec.Backend).To(Equal(nvke.BackendPodVM), "the placement spec is for a cluster whose control plane nodes are pods")
		podNamespace := expectSucceed(podvmPodNamespaceOf(ctx, test))

		By("Verifying the control plane Service has the endpoint that the cluster reports")
		Expect(test.cluster.ControlPlaneEndpoint).NotTo(BeNil(), "the cluster should report the endpoint it was created with")
		endpoint := test.cluster.ControlPlaneEndpoint
		var service corev1.Service
		serviceKey := client.ObjectKey{Namespace: podNamespace, Name: test.cluster.Name + podvmControlPlaneServiceSuffix}
		Expect(test.k8sClient.Get(ctx, serviceKey, &service)).To(Succeed(), "get the control plane Service")
		addresses := make([]string, 0, len(service.Status.LoadBalancer.Ingress))
		for _, ingress := range service.Status.LoadBalancer.Ingress {
			addresses = append(addresses, ingress.IP)
		}
		Expect(addresses).To(ConsistOf(endpoint.Host), "the Service should have the address of the endpoint and no other")
		ports := make([]int, 0, len(service.Spec.Ports))
		for _, port := range service.Spec.Ports {
			ports = append(ports, int(port.Port))
		}
		Expect(ports).To(ContainElement(endpoint.Port), "the Service should serve the port of the endpoint")

		By("Verifying each control plane node is a running pod with the name of the node")
		nodeNames := expectSucceed(test.nvke.ControlPlaneNodeNames(ctx, test.cluster.ID))
		pods := expectSucceed(podvmControlPlanePods(ctx, test, podNamespace))
		podNames := make([]string, 0, len(pods))
		hosts := map[string]struct{}{}
		for _, pod := range pods {
			Expect(pod.Status.Phase).To(Equal(corev1.PodRunning), "control plane pod %s should run", pod.Name)
			podNames = append(podNames, pod.Name)
			hosts[pod.Spec.NodeName] = struct{}{}
		}
		Expect(podNames).To(ConsistOf(nodeNames), "the provider should have one pod for each control plane node of NVKE")

		By("Verifying the control plane nodes are spread over the failure domains and the host nodes")
		published := expectSucceed(controlPlaneFailureDomainsOf(ctx, test))
		Expect(published).NotTo(BeEmpty(), "the Cluster of Cluster API should publish the failure domains of the provider")
		machineDomains := expectSucceed(machineFailureDomainsOf(ctx, test))
		used := map[string]struct{}{}
		for _, name := range nodeNames {
			Expect(machineDomains).To(HaveKey(name), "control plane node %s should have a Machine of Cluster API", name)
			Expect(published).To(ContainElement(machineDomains[name]), "the Machine of %s should name a failure domain that the Cluster publishes", name)
			used[machineDomains[name]] = struct{}{}
		}
		// With fewer failure domains than nodes, two nodes must share one.
		want := min(len(nodeNames), len(published))
		Expect(used).To(HaveLen(want), "%d control plane Machines should be in %d failure domains, and they name %v", len(nodeNames), want, machineDomains)
		Expect(len(hosts)).To(BeNumerically(">=", want), "the control plane pods should run on at least %d host nodes", want)
	}, Label("post-ready"), NodeTimeout(5*time.Minute))
}
