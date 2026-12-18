// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/dsx-ai-factory/nvke/controller/api"
)

const upgradeStartingKubernetesVersion = "1.36.8"

var upgradeKubernetesVersionChain = []string{"1.37.4"}

// upgradeHops returns the leading part of the chain a run walks. NKE_E2E_UPGRADE_HOPS
// caps it; unset, zero or invalid means the whole chain. Each hop recycles every
// control-plane node, about 45 minutes on the nico-vms lane.
func upgradeHops() []string {
	n, err := strconv.Atoi(os.Getenv("NKE_E2E_UPGRADE_HOPS"))
	if err != nil || n <= 0 || n >= len(upgradeKubernetesVersionChain) {
		return upgradeKubernetesVersionChain
	}
	return upgradeKubernetesVersionChain[:n]
}

// upgradeTargets returns the versions an entry upgrades the control plane to.
// It returns the shape's upgradeTo when that is set, and upgradeHops otherwise.
func upgradeTargets(shape clusterShape) []string {
	if len(shape.upgradeTo) > 0 {
		return shape.upgradeTo
	}
	return upgradeHops()
}

// validateK8sUpgrade upgrades the control plane to each of targets in turn.
func validateK8sUpgrade(test *tenantTest, targets []string) {
	for _, targetVersion := range targets {
		It(fmt.Sprintf("upgrades the control plane Kubernetes version to %s", targetVersion),
			upgradeControlPlaneTo(test, targetVersion),
			Label("lifecycle", "upgrade"), NodeTimeout(2*time.Hour+15*time.Minute))
	}
}

func upgradeControlPlaneTo(test *tenantTest, targetVersion string) func(context.Context) {
	return func(ctx context.Context) {
		currentVersion := test.cluster.ControlPlaneKubernetesVersion
		Expect(currentVersion).NotTo(Equal(targetVersion), "upgrade validation requires the cluster to be below the target version")

		originalNodes, originalDesiredCount := expectControlPlaneNodes(ctx, test)
		originalControlPlaneNodes := make(map[openapi_types.UUID]struct{}, len(originalNodes))
		for _, node := range originalNodes {
			originalControlPlaneNodes[node.ID] = struct{}{}
		}

		By(fmt.Sprintf("Upgrading the control plane from %s to %s", currentVersion, targetVersion))
		upgraded, err := test.nvke.UpgradeClusterControlPlane(ctx, test.cluster.ID, targetVersion)
		Expect(err).NotTo(HaveOccurred(), "should request the control-plane upgrade")
		Expect(upgraded.ControlPlaneKubernetesVersion).To(Equal(targetVersion))

		By("Observing the control-plane upgrade start")
		Eventually(func(ctx context.Context) bool {
			currentCluster, getErr := test.nvke.GetCluster(ctx, test.cluster.ID)
			if getErr != nil {
				return false
			}
			return conditionIsTrue(currentCluster.Conditions.ControlPlaneUpgrading) || conditionIsTrue(currentCluster.Conditions.CpNodesRecycling)
		}).WithContext(ctx).WithTimeout(30*time.Minute).WithPolling(test.timeouts.Poll).
			Should(BeTrue(), "control-plane upgrade should enter an in-progress state")

		By("Waiting for the control-plane upgrade to complete")
		cluster, err := test.nvke.WaitForControlPlaneUpgradeComplete(ctx, test.cluster.ID, targetVersion)
		Expect(err).NotTo(HaveOccurred(), "control-plane upgrade should complete")
		test.cluster = cluster

		By("Verifying recycled control-plane nodes were replaced")
		// The upgrade already waited for recycling to converge above, so the
		// control plane is effectively rolled by now; the single-create Provision
		// window is ample for this confirming wait.
		Expect(test.nvke.WaitForControlPlaneNodesRolled(ctx, test.cluster.ID, originalDesiredCount, originalControlPlaneNodes, test.timeouts.Provision)).
			To(Succeed(), "controller-managed control plane should finish rolling onto replacement nodes")
		currentControlPlaneNodes, _ := expectControlPlaneNodes(ctx, test)
		Expect(currentControlPlaneNodes).To(HaveLen(originalDesiredCount), "control plane should retain its desired node count")

		for _, node := range currentControlPlaneNodes {
			if _, existed := originalControlPlaneNodes[node.ID]; existed {
				Fail(fmt.Sprintf("control-plane node %s should have been recycled during upgrade", node.ID))
			}
			Expect(node.Conditions.Provisioned.Status).To(Equal(api.ConditionStatusTrue), "replacement control-plane node %s should be provisioned", node.Name)
			Expect(node.Conditions.KubernetesReady.Status).To(Equal(api.ConditionStatusTrue), "replacement control-plane node %s should be KubernetesReady", node.Name)
		}

		By("Verifying kubeadm-config records the target Kubernetes version after the replacement nodes are Ready")
		tenantClient := expectSucceed(test.tenantClients.GetClient(ctx, test.cluster.Name))
		Eventually(func(ctx context.Context) error {
			return assertKubeadmKubernetesVersion(ctx, tenantClient, targetVersion)
		}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())

		replacementControlPlaneNodeNames := make([]string, 0, len(currentControlPlaneNodes))
		for _, node := range currentControlPlaneNodes {
			replacementControlPlaneNodeNames = append(replacementControlPlaneNodeNames, node.Name)
		}
		validateOVNLifecycleTraffic(ctx, test, "Kubernetes upgrade to "+targetVersion, replacementControlPlaneNodeNames...)
	}
}

func assertKubeadmKubernetesVersion(ctx context.Context, tenantClient client.Client, expected string) error {
	var configMap corev1.ConfigMap
	if err := tenantClient.Get(ctx, client.ObjectKey{Namespace: kubeSystemNamespace, Name: kubeadmConfigMapName}, &configMap); err != nil {
		return fmt.Errorf("getting kubeadm ConfigMap: %w", err)
	}
	clusterConfiguration := configMap.Data[kubeadmConfigDataKey]
	if strings.TrimSpace(clusterConfiguration) == "" {
		return fmt.Errorf("kubeadm ConfigMap is missing non-empty %q data", kubeadmConfigDataKey)
	}

	configJSON, err := yaml.YAMLToJSON([]byte(clusterConfiguration))
	if err != nil {
		return fmt.Errorf("converting kubeadm ClusterConfiguration to JSON: %w", err)
	}
	var config struct {
		KubernetesVersion string `json:"kubernetesVersion"`
	}
	if err := json.Unmarshal(configJSON, &config); err != nil {
		return fmt.Errorf("decoding kubeadm ClusterConfiguration: %w", err)
	}
	actual := strings.TrimPrefix(strings.TrimSpace(config.KubernetesVersion), "v")
	want := strings.TrimPrefix(strings.TrimSpace(expected), "v")
	if actual != want {
		return fmt.Errorf("kubeadm-config kubernetesVersion = %q, want %q", config.KubernetesVersion, expected)
	}
	return nil
}

// expectControlPlaneNodes returns the cluster's control-plane nodes and their
// desired count.
func expectControlPlaneNodes(ctx context.Context, test *tenantTest) ([]api.Node, int) {
	GinkgoHelper()

	controlPlane := expectSucceed(test.nvke.GetClusterControlPlane(ctx, test.cluster.ID))
	nodes := expectSucceed(test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true))
	return nodes, controlPlane.Config.DesiredCount
}

func conditionIsTrue(condition *api.Condition) bool {
	return condition != nil && condition.Status == api.ConditionStatusTrue
}
