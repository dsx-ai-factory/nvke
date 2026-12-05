// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/kube"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/nvke"
)

// validateNodeReadinessPostCreate checks that the complete desired topology is
// Ready through both user-facing surfaces: the controller's API and the tenant Kubernetes
// API itself, within timeout.
func validateNodeReadinessPostCreate(test *tenantTest, timeout time.Duration) {
	It("brings every desired node to Ready", func(ctx context.Context) {
		expectedPools := expectedNodeCounts(test.spec)
		expectedNodeCount := clusterNodeCount(test.spec)

		// On the way out rather than at each failed poll. The assertion below
		// returns the first node that is not ready and says nothing about the
		// rest, and a spec timeout reports no node at all, so the one failure
		// this lane keeps hitting is the one that collected nothing: the
		// provision succeeds, so the collector on that path never fires.
		//
		// Detached because a spec that timed out arrives here with its
		// context already canceled, which is exactly when this matters.
		detached := context.WithoutCancel(ctx)
		DeferCleanup(func() {
			if !CurrentSpecReport().Failed() || test.cluster == nil {
				return
			}
			test.collectDiagnostics(detached, test.cluster.ID)
		})

		By("Asserting the controller reports KubernetesReady for every desired node")
		Eventually(test.nodesReadyWithProgress(readinessProgressEvery)).WithContext(ctx).
			WithTimeout(test.timeouts.Provision).WithPolling(1*time.Second).
			Should(Succeed(), "all desired nodes should become ready in the controller")
		if len(test.toleratedUnreadyWorkers) > 0 {
			diagCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
			test.collectDiagnostics(diagCtx, test.cluster.ID)
			cancel()
		}

		By("Asserting the tenant cluster reports Ready for every desired node")
		test.log.Info("Building an authenticated client for the tenant cluster")
		var tenantClient client.Client
		Eventually(func(ctx context.Context) error {
			var err error
			tenantClient, err = test.tenantClients.GetClient(ctx, test.cluster.Name)
			return err
		}).WithContext(ctx).WithTimeout(1 * time.Minute).WithPolling(1 * time.Second).Should(Succeed())
		var readyNodeNames []string
		test.log.Info("Checking nodes in tenant cluster")
		Eventually(func(ctx context.Context) error {
			var err error
			readyNodeNames, err = validateNodesReadyInCluster(ctx, test, tenantClient, expectedPools)
			return err
		}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(1 * time.Second).Should(Succeed())

		test.log.Info("All desired tenant nodes are ready", "count", expectedNodeCount, "nodes", readyNodeNames)
		// A canary: a small tenant is Ready in about 14 minutes, so hitting 45 is a 3x regression.
		// It grows a minute per node above ten, since a larger tenant takes longer to join.
		// Extra 6m covers post-acceptance diagnostics (2m), tenant client setup (1m), and tenant node check (2m).
	}, Label("readiness"), SpecTimeout(timeout+6*time.Minute))
}

// expectedNodeCounts returns the desired node count of every node pool in spec,
// keyed by pool name. The control plane has no pool, so its nodes are not in the
// map; see controlPlaneConfigNodeCount.
func expectedNodeCounts(spec nvke.ClusterSpec) map[string]int {
	counts := make(map[string]int, len(spec.Workers))
	for _, pool := range spec.Workers {
		counts[pool.Name] = pool.DesiredNodeCount
	}
	return counts
}

// controlPlaneConfigNodeCount returns how many nodes spec's cluster-level
// controlPlaneConfig asks for: the nodes that belong to no node pool.
func controlPlaneConfigNodeCount(spec nvke.ClusterSpec) int {
	if spec.ControlPlane.Config == nil {
		return 0
	}
	return spec.ControlPlane.Config.DesiredCount
}

// controlPlaneNodeCount returns how many control-plane nodes spec asks for.
func controlPlaneNodeCount(spec nvke.ClusterSpec) int {
	return controlPlaneConfigNodeCount(spec)
}

// clusterNodeCount returns how many nodes spec asks for in total: every
// node-pool node plus the nodes of a controlPlaneConfig.
func clusterNodeCount(spec nvke.ClusterSpec) int {
	return totalExpectedNodes(expectedNodeCounts(spec)) + controlPlaneConfigNodeCount(spec)
}

func totalExpectedNodes(expectedPools map[string]int) int {
	total := 0
	for _, count := range expectedPools {
		total += count
	}
	return total
}

// readinessProgressEvery is how often the wait below says what it is waiting
// for. The assertion polls every second, so logging each failure would write
// 2700 identical lines over a full budget; a minute is often enough to show a
// node changing state and rare enough to read.
const readinessProgressEvery = time.Minute

// nodesReadyWithProgress is assertDesiredNodesReady, reporting what is still
// outstanding as it goes.
//
// Without it the readiness wait is silent for its whole budget, so a run that
// is making progress and one that is stuck look identical until the timeout,
// and the timeout names only whichever node happened to fail last.
func (t *tenantTest) nodesReadyWithProgress(every time.Duration) func(context.Context) error {
	start := time.Now()
	var last time.Time
	gate := newReadinessGraceGate(workerReadinessGrace, start.Add(t.timeouts.Provision))
	return func(ctx context.Context) error {
		err := t.assertDesiredNodesReadyWithGate(ctx, gate)
		if err != nil && time.Since(last) >= every {
			last = time.Now()
			t.log.Info("waiting for nodes to become ready",
				"elapsed", time.Since(start).Round(time.Second).String(),
				"outstanding", err.Error())
		}
		return err
	}
}

// assertDesiredNodesReadyWithGate polls for 100% of desired nodes first. When
// minWorkerReadyPercent < 100 and the threshold is met, it keeps polling for
// 100% until gate's grace window expires, then accepts partial readiness and
// records the unready workers by name.
func (t *tenantTest) assertDesiredNodesReadyWithGate(ctx context.Context, gate *readinessGraceGate) error {
	if err := t.assertDesiredNodesReady(ctx); err == nil {
		t.toleratedUnreadyWorkers = nil
		return nil
	} else if minWorkerReadyPercent >= 100 {
		return err
	}

	if desired := controlPlaneConfigNodeCount(t.spec); desired > 0 {
		if err := t.nvke.AssertControlPlaneNodesReady(ctx, t.cluster.ID, desired); err != nil {
			gate.check(time.Now(), false)
			return err
		}
	}
	pools, err := t.nvke.ListNodePools(ctx, t.cluster.ID)
	if err != nil {
		return err
	}
	nodes, err := t.nvke.ListClusterNodes(ctx, t.cluster.ID)
	if err != nil {
		return err
	}
	readyWorkers, unready, err := evaluateControllerNodeReadiness(pools, nodes, expectedNodeCounts(t.spec), minWorkerReadyPercent)
	if err != nil {
		gate.check(time.Now(), false)
		return err
	}
	accept, remaining := gate.check(time.Now(), true)
	if !accept {
		return fmt.Errorf("threshold met (%d ready workers, %d still pending); waiting up to %s grace window for 100%% readiness",
			readyWorkers, len(unready), remaining.Round(time.Second))
	}

	t.readyWorkers = readyWorkers
	t.toleratedUnreadyWorkers = toleratedWorkerSet(unready)
	names := make([]string, 0, len(unready))
	for _, w := range unready {
		names = append(names, w.Name)
		t.log.Info("worker did not finish deployment after grace window (tolerated)",
			"node", w.Name, "pool", w.Pool, "nodeID", w.NodeID, "ip", w.IP, "reason", w.Reason)
	}
	summary := fmt.Sprintf("proceeding with %d ready workers (%d did not finish deployment after %s grace window, minWorkerReadyPercent=%d%%): %s",
		readyWorkers, len(unready), workerReadinessGrace, minWorkerReadyPercent, strings.Join(names, ", "))
	t.log.Info(summary)
	AddReportEntry("unprovisioned-workers", summary)
	return nil
}

// assertDesiredNodesReady checks that the controller reports every desired node of the
// cluster KubernetesReady, including a controller-managed control plane. The
// caller controls retries.
func (t *tenantTest) assertDesiredNodesReady(ctx context.Context) error {
	if err := t.nvke.AssertNodeConditions(ctx, t.cluster.ID, expectedNodeCounts(t.spec), nvke.IsNodeReady); err != nil {
		return err
	}
	if desired := controlPlaneConfigNodeCount(t.spec); desired > 0 {
		return t.nvke.AssertControlPlaneNodesReady(ctx, t.cluster.ID, desired)
	}
	return nil
}

// validateNodesReadyInCluster checks that the nodes of expectedPools, plus the
// desired controller-managed control-plane nodes, are Ready in the tenant
// cluster. It returns their names.
func validateNodesReadyInCluster(
	ctx context.Context,
	test *tenantTest,
	tenantClient client.Client,
	expectedPools map[string]int,
) ([]string, error) {
	if minWorkerReadyPercent < 100 && len(test.toleratedUnreadyWorkers) > 0 {
		pools, err := test.nvke.ListNodePools(ctx, test.cluster.ID)
		if err != nil {
			return nil, err
		}
		clusterNodes, err := test.nvke.ListClusterNodes(ctx, test.cluster.ID)
		if err != nil {
			return nil, err
		}
		poolNameByID := make(map[string]string, len(pools))
		for _, p := range pools {
			poolNameByID[p.ID.String()] = p.Name
		}
		expectedByPool := make(map[string][]string, len(expectedPools))
		for _, n := range clusterNodes {
			if name, ok := poolNameByID[n.NodePoolID.String()]; ok {
				if _, want := expectedPools[name]; want {
					expectedByPool[name] = append(expectedByPool[name], n.Name)
				}
			}
		}
		var cpNames []string
		if test.spec.ControlPlane.Config != nil {
			var desired int
			desired, err = currentControllerControlPlaneCount(ctx, test)
			if err != nil {
				return nil, err
			}
			cpNames, err = test.nvke.ControlPlaneNodeNames(ctx, test.cluster.ID)
			if err != nil {
				return nil, err
			}
			if len(cpNames) != desired {
				return nil, fmt.Errorf("controller reports %d controller-managed control-plane nodes; want %d", len(cpNames), desired)
			}
		}
		var tenantNodes corev1.NodeList
		if err = tenantClient.List(ctx, &tenantNodes); err != nil {
			return nil, fmt.Errorf("listing tenant Kubernetes nodes: %w", err)
		}
		readyNames, readyWorkers, unready, err := evaluateTenantNodeReadiness(expectedByPool, expectedPools, cpNames, tenantNodes.Items, minWorkerReadyPercent)
		if err != nil {
			return nil, err
		}
		test.readyWorkers = readyWorkers
		tolerated := make(map[string]bool, len(unready))
		for name := range test.toleratedUnreadyWorkers {
			if strings.HasPrefix(name, "<uncreated-") {
				tolerated[name] = true
			}
		}
		for _, name := range unready {
			tolerated[name] = true
		}
		if len(tolerated) > 0 {
			test.toleratedUnreadyWorkers = tolerated
			test.log.Info("tenant cluster node readiness accepted with tolerated worker failures",
				"readyWorkers", readyWorkers, "unready", unready)
		} else {
			test.toleratedUnreadyWorkers = nil
		}
		return readyNames, nil
	}

	expectedNodes, err := test.nvke.ListExpectedNodes(ctx, test.cluster.ID, expectedPools)
	if err != nil {
		return nil, err
	}

	expectedNodeNames := make([]string, 0, len(expectedNodes))
	for _, node := range expectedNodes {
		expectedNodeNames = append(expectedNodeNames, node.Name)
	}
	if test.spec.ControlPlane.Config != nil {
		desired, err := currentControllerControlPlaneCount(ctx, test)
		if err != nil {
			return nil, err
		}
		controlPlaneNames, err := test.nvke.ControlPlaneNodeNames(ctx, test.cluster.ID)
		if err != nil {
			return nil, err
		}
		if len(controlPlaneNames) != desired {
			return nil, fmt.Errorf("controller reports %d controller-managed control-plane nodes; want %d", len(controlPlaneNames), desired)
		}
		expectedNodeNames = append(expectedNodeNames, controlPlaneNames...)
	}
	sort.Strings(expectedNodeNames)

	if err := workloadNodesReady(ctx, tenantClient, expectedNodeNames); err != nil {
		return nil, err
	}
	return expectedNodeNames, nil
}

// assertControlPlaneNodesReadyInTenant checks the controller's control-plane node names
// against Ready nodes in the workload Kubernetes API.
func assertControlPlaneNodesReadyInTenant(
	ctx context.Context,
	workloadClients *kube.TenantClientFactory,
	controller *nvke.Client,
	cluster *api.Cluster,
	desired int,
	timeout time.Duration,
) {
	GinkgoHelper()

	var workloadClient client.Client
	Eventually(func(ctx context.Context) error {
		var err error
		workloadClient, err = workloadClients.GetClient(ctx, cluster.Name)
		return err
	}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())

	Eventually(func(ctx context.Context) error {
		names, err := controller.ControlPlaneNodeNames(ctx, cluster.ID)
		if err != nil {
			return err
		}
		if len(names) != desired {
			return fmt.Errorf("controller reports %d controller-managed control-plane nodes; want %d", len(names), desired)
		}
		return workloadNodesReady(ctx, workloadClient, names)
	}).WithContext(ctx).WithTimeout(timeout).WithPolling(5*time.Second).
		Should(Succeed(), "controller-managed control-plane nodes should be Ready in the tenant API")
}

// workloadNodesReady checks the expected node identities directly through the workload API.
func workloadNodesReady(ctx context.Context, tenantClient client.Reader, expectedNodeNames []string) error {
	var tenantNodes corev1.NodeList
	if err := tenantClient.List(ctx, &tenantNodes); err != nil {
		return fmt.Errorf("listing tenant Kubernetes nodes: %w", err)
	}
	for _, nodeName := range expectedNodeNames {
		nodeIndex := slices.IndexFunc(tenantNodes.Items, func(node corev1.Node) bool {
			return node.Name == nodeName
		})
		if nodeIndex < 0 {
			return fmt.Errorf("tenant cluster does not report expected node %q", nodeName)
		}
		ready, detail := kubernetesNodeReady(&tenantNodes.Items[nodeIndex])
		if !ready {
			return fmt.Errorf("tenant Kubernetes node %q is not Ready: %s", nodeName, detail)
		}
	}

	return nil
}

func kubernetesNodeReady(node *corev1.Node) (bool, string) {
	for _, condition := range node.Status.Conditions {
		if condition.Type != corev1.NodeReady {
			continue
		}
		if condition.Status == corev1.ConditionTrue {
			return true, string(condition.Status)
		}
		return false, fmt.Sprintf("%s (%s: %s)", condition.Status, condition.Reason, condition.Message)
	}
	return false, "Ready condition missing"
}
