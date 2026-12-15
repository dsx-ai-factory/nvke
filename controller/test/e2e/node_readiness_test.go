// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/nvke"
)

// replacedNodesEntry is the report entry naming the tenant nodes the controller replaced; qualify result reads it.
const replacedNodesEntry = "replaced-nodes"

// nodeReplacements tracks a tenant's node-pool nodes from its create on, to name the ones the controller replaced.
type nodeReplacements struct {
	// start is when counting began at the cluster create, or zero when it began at the readiness wait.
	start time.Time
	// listings counts the recorded listings, and listedAt is when the last one was taken.
	listings int
	listedAt time.Time
	// widestGap is the longest time from start to the first listing or between two listings.
	widestGap time.Duration
	// seen holds every node-pool node listed with its last instance and machine ids, and firstSeen its first listing.
	seen      map[openapi_types.UUID]api.Node
	firstSeen map[openapi_types.UUID]int
	// current holds the nodes of the last listing, and removedAt the first listing that missed a node seen before.
	current   map[openapi_types.UUID]bool
	removedAt int
	// reported is set once the entry is added, so a tenant reports once.
	reported bool
	// fallback is the readiness wait settling for the worker threshold, or nil when every worker came up.
	fallback *workerFallback
}

// workerFallback is the Ready and desired worker counts a readiness wait settled for, and the workers left out.
type workerFallback struct {
	ready, desired int
	unready        []unreadyWorker
}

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
			if nodeProvisioningTimeout > 0 {
				nodes, err := test.nvke.ListClusterNodes(detached, test.cluster.ID)
				test.addReplacedNodesEntry(nodes, err)
			}
			test.collectDiagnostics(detached, test.cluster.ID)
		})

		By("Asserting the controller reports KubernetesReady for every desired node")
		// A worker the controller replaces after nodeProvisioningTimeout boots again, so the wait grows by that timeout.
		budget := test.timeouts.Provision + nodeProvisioningTimeout
		Eventually(test.nodesReadyWithProgress(readinessProgressEvery, budget)).WithContext(ctx).
			WithTimeout(budget).WithPolling(1*time.Second).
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
	}, Label("readiness"), SpecTimeout(timeout+nodeProvisioningTimeout+6*time.Minute))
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
func (t *tenantTest) nodesReadyWithProgress(every, budget time.Duration) func(context.Context) error {
	start := time.Now()
	var last time.Time
	gate := newReadinessGraceGate(workerReadinessGrace, start.Add(budget))
	return func(ctx context.Context) error {
		// A replaced node's row lasts at least nodeProvisioningTimeout, so a listing a minute sees every one.
		if nodeProvisioningTimeout > 0 && time.Since(t.replacements.listedAt) >= every {
			nodes, err := t.nvke.ListClusterNodes(ctx, t.cluster.ID)
			if err != nil {
				return err
			}
			t.replacements.record(nodes, time.Now())
		}
		err := t.assertDesiredNodesReadyWithGate(ctx, gate)
		if err == nil && nodeProvisioningTimeout > 0 {
			nodes, listErr := t.nvke.ListClusterNodes(ctx, t.cluster.ID)
			t.addReplacedNodesEntry(nodes, listErr)
		}
		if err != nil && time.Since(last) >= every {
			last = time.Now()
			t.log.Info("waiting for nodes to become ready",
				"elapsed", time.Since(start).Round(time.Second).String(),
				"outstanding", err.Error())
		}
		return err
	}
}

// recordNodes lists cluster id's nodes into t.replacements every interval until the returned func is called.
func (t *tenantTest) recordNodes(ctx context.Context, id openapi_types.UUID, every time.Duration) func() {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			if nodes, err := t.nvke.ListClusterNodes(ctx, id); err == nil {
				t.replacements.record(nodes, time.Now())
			} else if ctx.Err() == nil {
				t.log.Info("could not list the tenant's nodes to count replacements", "err", err.Error())
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(every):
			}
		}
	})
	return func() {
		cancel()
		wg.Wait()
	}
}

// addReplacedNodesEntry logs and reports the node-pool nodes the controller replaced, once per tenant.
func (t *tenantTest) addReplacedNodesEntry(final []api.Node, listErr error) {
	summary, ok := t.replacements.report(final, listErr, time.Now(), nodeProvisioningTimeout)
	if !ok {
		return
	}
	t.log.Info(summary)
	AddReportEntry(replacedNodesEntry, summary)
}

// record adds the node-pool nodes of one listing taken at at, keeping the last instance and machine id each node reported.
func (r *nodeReplacements) record(nodes []api.Node, at time.Time) {
	if r.seen == nil {
		r.seen, r.firstSeen = map[openapi_types.UUID]api.Node{}, map[openapi_types.UUID]int{}
	}
	if previous := cmp.Or(r.listedAt, r.start); !previous.IsZero() {
		r.widestGap = max(r.widestGap, at.Sub(previous))
	}
	r.listings++
	r.listedAt = at
	r.current = map[openapi_types.UUID]bool{}
	for _, node := range nodes {
		if node.ControlPlane {
			continue
		}
		r.current[node.ID] = true
		if _, ok := r.firstSeen[node.ID]; !ok {
			r.firstSeen[node.ID] = r.listings
		}
		if previous, ok := r.seen[node.ID]; ok {
			var nico api.NicoNodeProvider
			if node.Nico != nil {
				nico = *node.Nico
			}
			nico.InstanceID = cmp.Or(nico.InstanceID, nicoInstanceID(previous))
			nico.MachineID = cmp.Or(nico.MachineID, nicoMachineID(previous))
			node.Nico = &nico
		}
		r.seen[node.ID] = node
	}
	if r.removedAt == 0 && len(r.current) < len(r.seen) {
		r.removedAt = r.listings
	}
}

// report returns the summary after recording final, or false when this tenant was reported already.
// A failed final listing is named in the summary rather than recorded.
func (r *nodeReplacements) report(final []api.Node, listErr error, at time.Time, timeout time.Duration) (string, bool) {
	if r.reported {
		return "", false
	}
	r.reported = true
	if listErr == nil {
		r.record(final, at)
	}
	summary := r.summary(timeout)
	if listErr != nil {
		summary += fmt.Sprintf("; the final listing failed (%v), so a node replaced after the last listing may be missing", listErr)
	}
	return summary, true
}

// fellBackToThreshold records that the readiness wait accepted ready of desired workers without unready.
func (r *nodeReplacements) fellBackToThreshold(ready, desired int, unready []unreadyWorker) {
	r.fallback = &workerFallback{ready: ready, desired: desired, unready: unready}
}

// describe returns the fallback with each unready worker as the last listing showed it.
func (f *workerFallback) describe(seen map[openapi_types.UUID]api.Node) string {
	nodes := make([]api.Node, 0, len(f.unready))
	for _, worker := range f.unready {
		node := api.Node{Name: worker.Name}
		if id, err := uuid.Parse(worker.NodeID); err == nil {
			if listed, ok := seen[id]; ok {
				node = listed
			}
		}
		nodes = append(nodes, node)
	}
	return fmt.Sprintf("fell back to threshold: %d/%d workers Ready; never came up: %s",
		f.ready, f.desired, strings.Join(describeNodes(nodes, ""), ", "))
}

// summary returns how many listed nodes the last listing lacked or showed deleting, naming them, their replacements
// and any window it missed.
func (r *nodeReplacements) summary(timeout time.Duration) string {
	if r.listings == 0 {
		return "replaced nodes: unknown, the tenant's nodes were never listed"
	}
	var removed, deleting, added []api.Node
	for id, node := range r.seen {
		switch {
		case !r.current[id]:
			removed = append(removed, node)
		case node.Conditions.Deleting.Status == api.ConditionStatusTrue:
			deleting = append(deleting, node)
		case r.removedAt > 0 && r.firstSeen[id] >= r.removedAt:
			added = append(added, node)
		}
	}
	summary := fmt.Sprintf("replaced nodes: %d", len(removed)+len(deleting))
	if replaced := append(describeNodes(removed, ""), describeNodes(deleting, ", being replaced")...); len(replaced) > 0 {
		summary += fmt.Sprintf(", %s; replacements: %s", strings.Join(replaced, ", "), cmp.Or(strings.Join(describeNodes(added, ""), ", "), "none"))
	}
	if r.fallback != nil {
		summary += "; " + r.fallback.describe(r.seen)
	}
	if r.start.IsZero() {
		summary += "; counted from the readiness wait, so a node replaced during the create wait is missing"
	}
	if r.widestGap > timeout {
		summary += fmt.Sprintf("; listings were up to %s apart, longer than the %s timeout, so a node replaced between two may be missing",
			r.widestGap.Round(time.Second), timeout)
	}
	return summary
}

// describeNodes returns nodes as "name (instance id, machine id<note>)", sorted by name.
func describeNodes(nodes []api.Node, note string) []string {
	slices.SortFunc(nodes, func(a, b api.Node) int { return strings.Compare(a.Name, b.Name) })
	described := make([]string, 0, len(nodes))
	for _, node := range nodes {
		described = append(described, fmt.Sprintf("%s (instance %s, machine %s%s)",
			node.Name, cmp.Or(nicoInstanceID(node), "unknown"), cmp.Or(nicoMachineID(node), "unknown"), note))
	}
	return described
}

// nicoInstanceID returns the Forge instance a node runs on, or empty before Forge allocates one.
func nicoInstanceID(node api.Node) string {
	if node.Nico == nil {
		return ""
	}
	return node.Nico.InstanceID
}

// nicoMachineID returns the Forge machine a node runs on, or empty before the node has an IP.
func nicoMachineID(node api.Node) string {
	if node.Nico == nil {
		return ""
	}
	return node.Nico.MachineID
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
	if nodeProvisioningTimeout > 0 {
		t.replacements.fellBackToThreshold(readyWorkers, readyWorkers+len(unready), unready)
	}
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
