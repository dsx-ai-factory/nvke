// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/nvke"
)

// replacedNodesEntry is the report entry naming the tenant nodes the controller replaced; qualify result reads it.
const replacedNodesEntry = "replaced-nodes"

// tenantDeleteEntry is the report entry saying who released the tenant's control planes; qualify result reads it.
const tenantDeleteEntry = "tenant-delete"

// earlyReplacementWait is how long an early replacement waits for a new node to be claimed before the pool shrinks back.
const earlyReplacementWait = 10 * time.Minute

// earlyRestoreTimeout bounds each call that sets a raised pool back once its caller's context is gone.
const earlyRestoreTimeout = time.Minute

// maxEarlyReplacements is the most stuck workers of one pool the readiness wait replaces together.
const maxEarlyReplacements = 3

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
	// current holds the nodes of the last listing, and removedAt each pool's first listing missing a node the controller removed.
	current   map[openapi_types.UUID]bool
	removedAt map[openapi_types.UUID]int
	// reported is set once the entry is added, so a tenant reports once.
	reported bool
	// fallback is the readiness wait settling for the worker threshold, or nil when every worker came up.
	fallback *workerFallback
	// early holds the batches of stuck workers the readiness wait tried to replace, the last one in flight until restored.
	early []*earlyReplacement
	// deferred holds the stuck workers left to the controller's own replacement.
	deferred map[openapi_types.UUID]bool
}

// workerFallback is the Ready and desired worker counts a readiness wait settled for, and the workers left out.
type workerFallback struct {
	ready, desired int
	unready        []unreadyWorker
}

// earlyReplacementClient is the part of the NVKE API an early replacement calls.
type earlyReplacementClient interface {
	ListNodePools(ctx context.Context, clusterID openapi_types.UUID) ([]api.NodePool, error)
	UpdateNodePoolDesiredCount(ctx context.Context, id openapi_types.UUID, desired int) (*api.NodePool, error)
	GetNode(ctx context.Context, nodeID openapi_types.UUID) (*api.Node, error)
	DeleteNode(ctx context.Context, id openapi_types.UUID, opts ...nvke.DeleteNodeOption) error
}

// earlyAction is the API work one listing calls for: shrink back the batch in flight, or raise a pool and remove a batch.
type earlyAction struct {
	restore, replace *earlyReplacement
	// deferred holds the stuck workers of the batch's pool beyond maxEarlyReplacements.
	deferred []api.Node
}

// earlyReplacement is a batch of stuck workers of one pool the readiness wait replaces by raising the pool, then removing them.
type earlyReplacement struct {
	// stuck holds the workers as listed when they were declared stuck at removedAt.
	stuck     []api.Node
	removedAt time.Time
	// pool is the node pool's name, desired the spec's node count it goes back to, and before its nodes when it was raised.
	pool    string
	desired int
	before  map[openapi_types.UUID]bool
	// replacements holds the new nodes of the pool claimed by the last listing before the pool shrank back.
	replacements []api.Node
	// removed holds the workers deleted, and restored is set once the pool is back at desired.
	removed  map[openapi_types.UUID]bool
	restored bool
	// after is the provisioning time past which the workers were declared stuck.
	after time.Duration
	// raised is the desired count the pool holds while the batch is in flight.
	raised int
	// rows holds every new row of the pool listed while the batch was in flight, claimed or not.
	rows map[openapi_types.UUID]bool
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
		DeferCleanup(func() error { return test.replacements.shrinkBackInFlight(detached, test.nvke, test.log) })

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

		tolerated := slices.Sorted(maps.Keys(test.toleratedUnreadyWorkers))
		msg := "All desired tenant nodes are ready"
		if len(tolerated) > 0 {
			msg = "Tenant nodes are ready except the tolerated unready workers"
		}
		test.log.Info(msg, "ready", len(readyNodeNames), "desired", expectedNodeCount, "tolerated", tolerated, "nodes", readyNodeNames)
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
	// latestStart leaves a replacement its whole wait and one more listing before the budget ends.
	latestStart := start.Add(budget - earlyReplacementWait - every)
	return func(ctx context.Context) error {
		// A replaced node's row lasts at least nodeProvisioningTimeout, so a listing a minute sees every one.
		if nodeProvisioningTimeout > 0 && time.Since(t.replacements.listedAt) >= every {
			nodes, err := t.nvke.ListClusterNodes(ctx, t.cluster.ID)
			if err != nil {
				return err
			}
			t.replacements.record(nodes, time.Now())
			if earlyReplaceAfter > 0 {
				if err := t.replaceStuckWorker(ctx, t.nvke, nodes, time.Now(), latestStart); err != nil {
					return err
				}
			}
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

// replaceStuckWorker lists the node pools when no batch is in flight and carries out the early replacement step one listing of nodes calls for.
func (t *tenantTest) replaceStuckWorker(ctx context.Context, c earlyReplacementClient, nodes []api.Node, now, latestStart time.Time) error {
	// A batch in flight only settles or waits, so a failed pool listing cannot hold its pool raised.
	var pools []api.NodePool
	if t.replacements.inFlight() == nil {
		var err error
		if pools, err = c.ListNodePools(ctx, t.cluster.ID); err != nil {
			return err
		}
	}
	action, err := t.replacements.nextEarlyAction(nodes, pools, expectedNodeCounts(t.spec), now, latestStart, earlyReplaceAfter)
	if err != nil {
		return err
	}
	return t.replacements.apply(ctx, c, t.log, action)
}

// nextEarlyAction returns the step one listing calls for: shrink back the batch in flight, start one, or none.
func (r *nodeReplacements) nextEarlyAction(nodes []api.Node, pools []api.NodePool, desired map[string]int,
	now, latestStart time.Time, after time.Duration,
) (earlyAction, error) {
	inFlight := r.inFlight()
	if inFlight != nil && inFlight.settle(nodes, now) {
		return earlyAction{restore: inFlight}, nil
	}
	if inFlight != nil || now.After(latestStart) {
		return earlyAction{}, nil
	}
	attempted := map[openapi_types.UUID]bool{}
	for _, e := range r.early {
		for _, w := range e.stuck {
			attempted[w.ID] = true
		}
	}
	// blocked holds the pools with a row being deleted, so a batch's rows are gone before its pool is raised again.
	blocked := map[openapi_types.UUID]bool{}
	removed := r.removedEarly()
	for _, n := range nodes {
		if n.Conditions.Deleting.Status == api.ConditionStatusTrue || removed[n.ID] {
			blocked[n.NodePoolID] = true
		}
	}
	var stuck []api.Node
	for _, n := range nodes {
		if !blocked[n.NodePoolID] && !r.deferred[n.ID] && !attempted[n.ID] && nvke.IsWorkerStuckProvisioning(n, now, after) &&
			(len(stuck) == 0 || n.NodePoolID == stuck[0].NodePoolID) {
			stuck = append(stuck, n)
		}
	}
	if len(stuck) == 0 {
		return earlyAction{}, nil
	}
	first := stuck[0]
	j := slices.IndexFunc(pools, func(p api.NodePool) bool { return p.ID == first.NodePoolID })
	if j < 0 {
		return earlyAction{}, fmt.Errorf("stuck worker %s is in node pool %s, which the cluster does not list", first.Name, first.NodePoolID)
	}
	pool := pools[j]
	want, ok := desired[pool.Name]
	if !ok {
		return earlyAction{}, fmt.Errorf("stuck worker %s is in node pool %q, which the spec does not ask for", first.Name, pool.Name)
	}
	if pool.DesiredNodeCount != want {
		return earlyAction{}, fmt.Errorf("node pool %q has desired count %d and the spec asks for %d, so stuck worker %s is not replaced",
			pool.Name, pool.DesiredNodeCount, want, first.Name)
	}
	k := min(len(stuck), maxEarlyReplacements)
	e := &earlyReplacement{stuck: stuck[:k], removedAt: now, pool: pool.Name, desired: want, before: map[openapi_types.UUID]bool{}, after: after}
	for _, n := range nodes {
		if n.NodePoolID == first.NodePoolID {
			e.before[n.ID] = true
		}
	}
	return earlyAction{replace: e, deferred: stuck[k:]}, nil
}

// apply shrinks back action.restore, or raises the pool of action.replace by its batch and force-removes each worker still stuck.
func (r *nodeReplacements) apply(ctx context.Context, c earlyReplacementClient, log logr.Logger, action earlyAction) error {
	if action.restore != nil {
		return action.restore.shrinkBack(ctx, c, log)
	}
	if len(action.deferred) > 0 && r.deferred == nil {
		r.deferred = map[openapi_types.UUID]bool{}
		log.Info("leaving stuck workers beyond a batch to the controller's own replacement", "nodes", joinNodeNames(action.deferred), "batchLimit", maxEarlyReplacements)
	}
	for _, d := range action.deferred {
		r.deferred[d.ID] = true
	}
	e := action.replace
	if e == nil {
		return nil
	}
	poolID := e.stuck[0].NodePoolID
	e.raised = e.desired + len(e.stuck)
	for _, w := range e.stuck {
		log.Info("replacing a stuck worker, new node first", "node", w.Name, "pool", e.pool, "raisedTo", e.raised,
			"instance", cmp.Or(nicoInstanceID(w), "unknown"), "machine", cmp.Or(nicoMachineID(w), "unknown"),
			"provisioningSince", w.Conditions.Provisioning.LastTransitionTime.UTC().Format(time.RFC3339), "declaredStuckAt", e.removedAt.UTC().Format(time.RFC3339),
			"nodeAgentReady", w.Conditions.NodeAgentReady.Message, "provisioning", w.Conditions.Provisioning.Message)
	}
	// e is recorded before the raise, so the exit restores the pool whatever fails below.
	r.early = append(r.early, e)
	var errs []error
	if _, err := c.UpdateNodePoolDesiredCount(ctx, poolID, e.raised); err != nil {
		log.Info("early replacement failed", "operation", "raise", "pool", e.pool, "err", err.Error())
		errs = append(errs, err)
	} else {
		for _, w := range e.stuck {
			if err := e.remove(ctx, c, log, w); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if len(e.removed) == len(e.stuck) {
		return nil
	}
	restoreCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), earlyRestoreTimeout)
	defer cancel()
	lowered := e.desired + len(e.removed)
	if _, err := c.UpdateNodePoolDesiredCount(restoreCtx, poolID, lowered); err != nil {
		log.Info("could not lower the raised pool, so it stays raised until the batch shrinks back", "pool", e.pool, "raisedTo", e.raised, "err", err.Error())
		return errors.Join(append(errs, err)...)
	}
	log.Info("lowered the raised pool to the workers removed", "pool", e.pool, "desiredCount", lowered)
	e.raised = lowered
	e.restored = len(e.removed) == 0
	return errors.Join(errs...)
}

// remove reads w again and force-removes it while it is still stuck, logging a recovered worker or a failed call.
func (e *earlyReplacement) remove(ctx context.Context, c earlyReplacementClient, log logr.Logger, w api.Node) error {
	operation := "get"
	node, err := c.GetNode(ctx, w.ID)
	if err == nil {
		if !nvke.IsWorkerStuckProvisioning(*node, e.removedAt, e.after) {
			log.Info("worker recovered before removal", "node", w.Name, "pool", e.pool)
			return nil
		}
		operation = "delete"
		err = c.DeleteNode(ctx, w.ID, nvke.WithForceUnreachable())
	}
	if err != nil {
		log.Info("early replacement failed", "operation", operation, "node", w.Name, "pool", e.pool, "err", err.Error())
		return err
	}
	if e.removed == nil {
		e.removed = map[openapi_types.UUID]bool{}
	}
	e.removed[w.ID] = true
	return nil
}

// shrinkBackInFlight sets the pool of a batch still in flight back to desired, within earlyRestoreTimeout.
func (r *nodeReplacements) shrinkBackInFlight(ctx context.Context, c earlyReplacementClient, log logr.Logger) error {
	e := r.inFlight()
	if e == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, earlyRestoreTimeout)
	defer cancel()
	return e.shrinkBack(ctx, c, log)
}

// inFlight returns the batch whose pool is still raised, or nil.
func (r *nodeReplacements) inFlight() *earlyReplacement {
	if n := len(r.early); n > 0 && !r.early[n-1].restored {
		return r.early[n-1]
	}
	return nil
}

// removedEarly returns the IDs of the workers the readiness wait removed early, or nil when it removed none.
func (r *nodeReplacements) removedEarly() map[openapi_types.UUID]bool {
	var ids map[openapi_types.UUID]bool
	for _, e := range r.early {
		for _, w := range e.stuck {
			if e.removed[w.ID] {
				if ids == nil {
					ids = map[openapi_types.UUID]bool{}
				}
				ids[w.ID] = true
			}
		}
	}
	return ids
}

// removedEarlyNames returns the names of the workers the readiness wait removed early, or nil when it removed none.
func (r *nodeReplacements) removedEarlyNames() map[string]bool {
	var names map[string]bool
	for _, e := range r.early {
		for _, w := range e.stuck {
			if e.removed[w.ID] {
				if names == nil {
					names = map[string]bool{}
				}
				names[w.Name] = true
			}
		}
	}
	return names
}

// surplusRow reports whether node is a row of a batch's raise that no provisioning workflow claimed.
func (r *nodeReplacements) surplusRow(id openapi_types.UUID, node api.Node) bool {
	return !nodeClaimed(node) && slices.ContainsFunc(r.early, func(e *earlyReplacement) bool { return e.rows[id] })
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
	removedEarly := r.removedEarly()
	for id, node := range r.seen {
		if r.current[id] || removedEarly[id] || r.surplusRow(id, node) || r.removedAt[node.NodePoolID] > 0 {
			continue
		}
		if r.removedAt == nil {
			r.removedAt = map[openapi_types.UUID]int{}
		}
		r.removedAt[node.NodePoolID] = r.listings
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

// settle records the new rows of the pool and those claimed so far, and reports whether the pool can shrink back.
func (e *earlyReplacement) settle(nodes []api.Node, now time.Time) bool {
	e.replacements = nil
	for _, n := range nodes {
		if n.NodePoolID != e.stuck[0].NodePoolID || e.before[n.ID] {
			continue
		}
		if e.rows == nil {
			e.rows = map[openapi_types.UUID]bool{}
		}
		e.rows[n.ID] = true
		if nodeClaimed(n) {
			e.replacements = append(e.replacements, n)
		}
	}
	return len(e.replacements) >= len(e.removed) || now.Sub(e.removedAt) >= earlyReplacementWait
}

// shrinkBack sets the pool back to desired and marks e restored.
func (e *earlyReplacement) shrinkBack(ctx context.Context, c earlyReplacementClient, log logr.Logger) error {
	if _, err := c.UpdateNodePoolDesiredCount(ctx, e.stuck[0].NodePoolID, e.desired); err != nil {
		return err
	}
	e.restored = true
	if len(e.replacements) == 0 {
		log.Info("no new node was claimed, so the pool shrank back without a replacement", "pool", e.pool, "removed", len(e.removed))
	} else {
		log.Info("new nodes were claimed, so the pool shrank back", "pool", e.pool, "removed", len(e.removed), "replacements", joinNodeNames(e.replacements))
	}
	return nil
}

// describe returns each removed worker with its machine and last messages, then each new node's state in the last listing.
func (e *earlyReplacement) describe(seen map[openapi_types.UUID]api.Node, current, removedEarly map[openapi_types.UUID]bool) string {
	var workers []string
	for _, w := range e.stuck {
		if !e.removed[w.ID] {
			continue
		}
		ids := cmp.Or(seen[w.ID], w)
		c := w.Conditions
		workers = append(workers, fmt.Sprintf("%s (pool %s raised to %d, instance %s, machine %s, provisioning since %s, declared stuck at %s, nodeAgentReady %q, provisioning %q)",
			w.Name, e.pool, e.raised, cmp.Or(nicoInstanceID(ids), "unknown"), cmp.Or(nicoMachineID(ids), "unknown"),
			c.Provisioning.LastTransitionTime.UTC().Format(time.RFC3339), e.removedAt.UTC().Format(time.RFC3339), c.NodeAgentReady.Message, c.Provisioning.Message))
	}
	var replacements []string
	for _, n := range e.replacements {
		node := cmp.Or(seen[n.ID], n)
		switch {
		case removedEarly[n.ID]:
			replacements = append(replacements, node.Name+" (replaced early by the suite)")
		case !current[n.ID]:
			replacements = append(replacements, node.Name+" (deleted by the controller)")
		case node.Conditions.Deleting.Status == api.ConditionStatusTrue:
			replacements = append(replacements, node.Name+" (being deleted by the controller)")
		case node.Conditions.KubernetesReady.Status == api.ConditionStatusTrue:
			replacements = append(replacements, fmt.Sprintf("%s (Ready at %s)", node.Name, node.Conditions.KubernetesReady.LastTransitionTime.UTC().Format(time.RFC3339)))
		default:
			replacements = append(replacements, node.Name+" (not Ready)")
		}
	}
	by := strings.Join(replacements, ", ")
	switch {
	case by == "" && e.restored:
		by = "none, no new node was claimed before the pool shrank back"
	case by == "":
		by = "a new node not yet claimed"
	}
	return strings.Join(workers, ", ") + " by " + by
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
		f.ready, f.desired, describeNodes(nodes))
}

// summary returns how many listed nodes the last listing lacked, naming them, the nodes being deleted, their replacements,
// the suite's early replacements and any window it missed.
func (r *nodeReplacements) summary(timeout time.Duration) string {
	if r.listings == 0 {
		return "replaced nodes: unknown, the tenant's nodes were never listed"
	}
	removedEarly, batchRows := map[openapi_types.UUID]bool{}, map[openapi_types.UUID]bool{}
	for _, e := range r.early {
		maps.Copy(removedEarly, e.removed)
		maps.Copy(batchRows, e.rows)
	}
	var removed, deleting, added []api.Node
	for id, node := range r.seen {
		switch {
		case removedEarly[id]:
		case !r.current[id] && r.surplusRow(id, node):
		case !r.current[id]:
			removed = append(removed, node)
		case node.Conditions.Deleting.Status == api.ConditionStatusTrue:
			deleting = append(deleting, node)
		case batchRows[id]:
		case r.removedAt[node.NodePoolID] > 0 && r.firstSeen[id] >= r.removedAt[node.NodePoolID]:
			added = append(added, node)
		}
	}
	summary := fmt.Sprintf("replaced nodes: %d", len(removed))
	if len(removed) > 0 {
		summary += ", " + describeNodes(removed)
	}
	if len(deleting) > 0 {
		summary += "; being deleted by the controller: " + describeNodes(deleting)
	}
	if len(removed)+len(deleting) > 0 {
		summary += "; replacements: " + cmp.Or(describeNodes(added), "none")
	}
	var batches []string
	for _, e := range r.early {
		if len(e.removed) > 0 {
			batches = append(batches, e.describe(r.seen, r.current, removedEarly))
		}
	}
	if len(batches) > 0 {
		summary += "; replaced early by the suite: " + strings.Join(batches, ", ")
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

// describeNodes returns nodes as "name (instance id, machine id)", sorted by name and joined by commas.
func describeNodes(nodes []api.Node) string {
	slices.SortFunc(nodes, func(a, b api.Node) int { return strings.Compare(a.Name, b.Name) })
	described := make([]string, 0, len(nodes))
	for _, node := range nodes {
		described = append(described, fmt.Sprintf("%s (instance %s, machine %s)",
			node.Name, cmp.Or(nicoInstanceID(node), "unknown"), cmp.Or(nicoMachineID(node), "unknown")))
	}
	return strings.Join(described, ", ")
}

// joinNodeNames returns the names of nodes in order, joined by commas.
func joinNodeNames(nodes []api.Node) string {
	names := make([]string, 0, len(nodes))
	for _, n := range nodes {
		names = append(names, n.Name)
	}
	return strings.Join(names, ", ")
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

// nodeClaimed reports whether a provisioning workflow has claimed node.
func nodeClaimed(node api.Node) bool {
	return node.Conditions.ProvisioningClaimed.Status == api.ConditionStatusTrue || node.Conditions.Provisioning.Status == api.ConditionStatusTrue
}

// assertDesiredNodesReadyWithGate polls for 100% of desired nodes first. When
// minWorkerReadyPercent < 100 and the threshold is met, it keeps polling for
// 100% until gate's grace window expires, then accepts partial readiness and
// records the unready workers by name.
func (t *tenantTest) assertDesiredNodesReadyWithGate(ctx context.Context, gate *readinessGraceGate) error {
	// A raised pool fails the desired-count check, which must not restart the grace window.
	if e := t.replacements.inFlight(); e != nil {
		return fmt.Errorf("early replacement of stuck workers %s in flight, node pool %s raised to %d", joinNodeNames(e.stuck), e.pool, e.raised)
	}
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
	readyWorkers, unready, err := evaluateControllerNodeReadiness(pools, nodes, t.replacements.removedEarly(), expectedNodeCounts(t.spec), minWorkerReadyPercent, earlyReplaceAfter > 0)
	accept, remaining := gate.observe(time.Now(), err)
	if err != nil {
		return err
	}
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
	if err := t.nvke.AssertNodeConditions(ctx, t.cluster.ID, expectedNodeCounts(t.spec), t.replacements.removedEarly(), nvke.IsNodeReady); err != nil {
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
		removed := test.replacements.removedEarly()
		for _, n := range clusterNodes {
			if removed[n.ID] {
				continue
			}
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

	expectedNodes, err := test.nvke.ListExpectedNodes(ctx, test.cluster.ID, expectedPools, test.replacements.removedEarly())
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
