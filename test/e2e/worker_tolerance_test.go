// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	openapi_types "github.com/oapi-codegen/runtime/types"
	corev1 "k8s.io/api/core/v1"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/nvke"
)

const monitoringPoolName = "monitoring"

// errNodePoolSurplus is the readiness error for a node pool listing more nodes than it wants.
var errNodePoolSurplus = errors.New("node pool has surplus nodes")

// unreadyWorker records a worker node that did not finish deploying or reach Ready.
type unreadyWorker struct {
	Name   string
	Pool   string
	NodeID string
	IP     string
	Reason string
}

func validateMinWorkerReadyPercent(pct int) error {
	if pct < 1 || pct > 100 {
		return fmt.Errorf("-e2e.min-worker-ready-percent is %d, must be between 1 and 100", pct)
	}
	return nil
}

func validateWorkerReadinessGrace(d time.Duration) error {
	if d < 0 {
		return fmt.Errorf("-e2e.worker-readiness-grace is %s, must be non-negative", d)
	}
	return nil
}

// validateEarlyReplaceAfter rejects an early replacement that the controller's own replacement after timeout would beat.
func validateEarlyReplaceAfter(after, timeout time.Duration) error {
	if after < 0 || after > 0 && after >= timeout {
		return fmt.Errorf("-e2e.early-replace-after is %s, must be 0 or shorter than -e2e.node-provisioning-timeout (%s)", after, timeout)
	}
	return nil
}

// minRequiredWorkers returns ceil(desired * pct / 100) using exact integer math.
func minRequiredWorkers(desired, pct int) int {
	if desired <= 0 {
		return 0
	}
	if pct >= 100 {
		return desired
	}
	return (desired*pct + 99) / 100
}

// poolMinReadyCount returns the minimum Ready node count for poolName.
// Monitoring pools always require 100% readiness; worker pools apply pct.
func poolMinReadyCount(poolName string, desired, pct int) int {
	if poolName == monitoringPoolName || pct >= 100 {
		return desired
	}
	return minRequiredWorkers(desired, pct)
}

// effectiveKapsBenchWorkers returns ready when partial worker tolerance recorded one and requested otherwise,
// or an error when rejectSurplus is set and ready is above requested.
func effectiveKapsBenchWorkers(requested, ready int, rejectSurplus bool) (int, error) {
	if rejectSurplus && ready > requested {
		return 0, fmt.Errorf("%d Ready workers; the tenant requested %d", ready, requested)
	}
	if ready > 0 {
		return ready, nil
	}
	return requested, nil
}

// readinessGraceGate waits for 100% of workers first, then holds for grace
// once the threshold is met before accepting partial readiness (or accepts
// immediately if the overall readiness deadline is about to expire while the
// threshold is met).
type readinessGraceGate struct {
	grace          time.Duration
	deadline       time.Time
	thresholdMetAt time.Time
}

func newReadinessGraceGate(grace time.Duration, deadline time.Time) *readinessGraceGate {
	return &readinessGraceGate{grace: grace, deadline: deadline}
}

// check returns (acceptPartial, remainingGrace):
//   - If thresholdMet is false, the timer resets and acceptPartial is false.
//   - If thresholdMet is true, acceptPartial becomes true once grace has
//     elapsed since the threshold was first met, or within 5s of deadline.
func (g *readinessGraceGate) check(now time.Time, thresholdMet bool) (bool, time.Duration) {
	if !thresholdMet {
		g.thresholdMetAt = time.Time{}
		return false, 0
	}
	if g.thresholdMetAt.IsZero() {
		g.thresholdMetAt = now
	}
	elapsed := now.Sub(g.thresholdMetAt)
	if elapsed >= g.grace {
		return true, 0
	}
	if !g.deadline.IsZero() && g.deadline.Sub(now) <= 5*time.Second {
		return true, 0
	}
	return false, g.grace - elapsed
}

// observe feeds the gate one poll's readiness error and reports whether readiness can be accepted, and the grace left.
func (g *readinessGraceGate) observe(now time.Time, err error) (bool, time.Duration) {
	accept, remaining := g.check(now, err == nil || errors.Is(err, errNodePoolSurplus))
	return accept && err == nil, remaining
}

func toleratedWorkerSet(unready []unreadyWorker) map[string]bool {
	if len(unready) == 0 {
		return nil
	}
	set := make(map[string]bool, len(unready))
	for _, w := range unready {
		set[w.Name] = true
	}
	return set
}

// filterOutToleratedK8sNodes removes tolerated unready worker nodes from nodes
// and returns the remaining nodes plus how many tolerated nodes were present.
func filterOutToleratedK8sNodes(nodes []corev1.Node, tolerated map[string]bool) ([]corev1.Node, int) {
	if len(tolerated) == 0 {
		return nodes, 0
	}
	filtered := make([]corev1.Node, 0, len(nodes))
	excluded := 0
	for _, n := range nodes {
		if tolerated[n.Name] && !nodeReady(n) {
			excluded++
			continue
		}
		filtered = append(filtered, n)
	}
	return filtered, excluded
}

// stillUnreadyToleratedWorkers returns the subset of tolerated workers that are
// missing from nodes or not Ready, so recovered workers stay subject to checks.
func stillUnreadyToleratedWorkers(tolerated map[string]bool, nodes []corev1.Node) map[string]bool {
	if len(tolerated) == 0 {
		return nil
	}
	ready := make(map[string]bool, len(tolerated))
	for _, n := range nodes {
		if tolerated[n.Name] && nodeReady(n) {
			ready[n.Name] = true
		}
	}
	stillUnready := make(map[string]bool, len(tolerated))
	for name := range tolerated {
		if !ready[name] {
			stillUnready[name] = true
		}
	}
	return stillUnready
}

// filterOutToleratedAPINodes removes tolerated unready worker nodes from recorded controller nodes.
func filterOutToleratedAPINodes(nodes []api.Node, tolerated map[string]bool) []api.Node {
	if len(tolerated) == 0 {
		return nodes
	}
	filtered := make([]api.Node, 0, len(nodes))
	for _, n := range nodes {
		if tolerated[n.Name] {
			continue
		}
		filtered = append(filtered, n)
	}
	return filtered
}

// evaluateControllerNodeReadiness checks controller-reported node readiness across
// expectedPools, leaving out the nodes in skip, enforcing 100% for monitoring pools and poolMinReadyCount for worker pools.
func evaluateControllerNodeReadiness(
	pools []api.NodePool,
	nodes []api.Node,
	skip map[openapi_types.UUID]bool,
	expectedPools map[string]int,
	pct int,
	rejectSurplus bool,
) (int, []unreadyWorker, error) {
	var (
		readyWorkerCount int
		unready          []unreadyWorker
		surplus          error
	)
	poolByName := make(map[string]api.NodePool, len(pools))
	for _, p := range pools {
		poolByName[p.Name] = p
	}

	nodesByPoolID := make(map[openapi_types.UUID][]api.Node)
	for _, n := range nodes {
		if skip[n.ID] {
			continue
		}
		nodesByPoolID[n.NodePoolID] = append(nodesByPoolID[n.NodePoolID], n)
	}

	poolNames := make([]string, 0, len(expectedPools))
	for name := range expectedPools {
		poolNames = append(poolNames, name)
	}
	sort.Strings(poolNames)

	for _, poolName := range poolNames {
		desired := expectedPools[poolName]
		pool, ok := poolByName[poolName]
		if !ok {
			return 0, nil, fmt.Errorf("controller does not report expected node pool %q", poolName)
		}
		if pool.DesiredNodeCount != desired {
			return 0, nil, fmt.Errorf("controller node pool %q has desired count %d; want %d",
				poolName, pool.DesiredNodeCount, desired)
		}

		poolNodes := nodesByPoolID[pool.ID]
		minReady := poolMinReadyCount(poolName, desired, pct)
		readyInPool, current := 0, 0
		var poolUnready []unreadyWorker

		for _, n := range poolNodes {
			if n.Conditions.Deleting.Status != api.ConditionStatusTrue {
				current++
			}
			ok, reason := nvke.IsNodeReady(n)
			if ok {
				readyInPool++
				continue
			}
			poolUnready = append(poolUnready, unreadyWorker{
				Name:   n.Name,
				Pool:   poolName,
				NodeID: n.ID.String(),
				IP:     n.IP,
				Reason: reason,
			})
		}

		if missing := desired - len(poolNodes); missing > 0 {
			for i := range missing {
				poolUnready = append(poolUnready, unreadyWorker{
					Name:   fmt.Sprintf("<uncreated-%s-%d>", poolName, i+1),
					Pool:   poolName,
					Reason: "node object not created by controller",
				})
			}
		}

		if rejectSurplus && current > desired {
			surplus = errors.Join(surplus, fmt.Errorf("%w: controller node pool %q reports %d nodes; want %d",
				errNodePoolSurplus, poolName, current, desired))
		}
		if readyInPool < minReady {
			return 0, poolUnready, fmt.Errorf(
				"node pool %q has %d/%d ready nodes; need at least %d (minWorkerReadyPercent=%d%%)",
				poolName, readyInPool, desired, minReady, pct,
			)
		}

		if poolName != monitoringPoolName {
			readyWorkerCount += readyInPool
		}
		unready = append(unready, poolUnready...)
	}

	return readyWorkerCount, unready, surplus
}

// evaluateTenantNodeReadiness checks tenant Kubernetes Node Ready conditions.
// Control-plane and monitoring nodes must all be Ready; worker pools must meet
// poolMinReadyCount. Any worker already marked tolerated is skipped unless it
// has since become Ready in K8s.
func evaluateTenantNodeReadiness(
	expectedByPool map[string][]string,
	desiredByPool map[string]int,
	cpNames []string,
	tenantNodes []corev1.Node,
	pct int,
) ([]string, int, []string, error) {
	var (
		readyNames       []string
		readyWorkerCount int
		unready          []string
	)
	byName := make(map[string]*corev1.Node, len(tenantNodes))
	for i := range tenantNodes {
		byName[tenantNodes[i].Name] = &tenantNodes[i]
	}

	for _, name := range cpNames {
		node, ok := byName[name]
		if !ok {
			return nil, 0, nil, fmt.Errorf("tenant cluster does not report expected control-plane node %q", name)
		}
		ready, detail := kubernetesNodeReady(node)
		if !ready {
			return nil, 0, nil, fmt.Errorf("tenant Kubernetes control-plane node %q is not Ready: %s", name, detail)
		}
		readyNames = append(readyNames, name)
	}

	poolNames := make([]string, 0, len(desiredByPool))
	for name := range desiredByPool {
		poolNames = append(poolNames, name)
	}
	sort.Strings(poolNames)

	for _, poolName := range poolNames {
		desired := desiredByPool[poolName]
		minReady := poolMinReadyCount(poolName, desired, pct)
		readyInPool := 0
		for _, name := range expectedByPool[poolName] {
			node, ok := byName[name]
			if !ok {
				unready = append(unready, name)
				continue
			}
			ready, _ := kubernetesNodeReady(node)
			if !ready {
				unready = append(unready, name)
				continue
			}
			readyInPool++
			readyNames = append(readyNames, name)
		}
		if readyInPool < minReady {
			return nil, 0, unready, fmt.Errorf(
				"tenant cluster pool %q has %d/%d Ready nodes; need at least %d (minWorkerReadyPercent=%d%%)",
				poolName, readyInPool, desired, minReady, pct,
			)
		}
		if poolName != monitoringPoolName {
			readyWorkerCount += readyInPool
		}
	}

	slices.Sort(readyNames)
	slices.Sort(unready)
	return readyNames, readyWorkerCount, unready, nil
}
