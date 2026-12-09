// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"fmt"
	"slices"
	"sort"

	openapi_types "github.com/oapi-codegen/runtime/types"
	corev1 "k8s.io/api/core/v1"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/nvke"
)

const monitoringPoolName = "monitoring"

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

// maxToleratedWorkerFailures returns the maximum number of worker nodes across
// non-monitoring pools allowed to fail deployment under pct.
func maxToleratedWorkerFailures(spec nvke.ClusterSpec, pct int) int {
	if pct >= 100 {
		return 0
	}
	allowed := 0
	for _, pool := range spec.Workers {
		if pool.Name == monitoringPoolName {
			continue
		}
		allowed += pool.DesiredNodeCount - minRequiredWorkers(pool.DesiredNodeCount, pct)
	}
	return allowed
}

// effectiveKapsBenchWorkers returns the actual Ready worker count when partial
// worker tolerance recorded one, falling back to the requested count otherwise.
func effectiveKapsBenchWorkers(requested, ready int) int {
	if ready > 0 {
		return ready
	}
	return requested
}

// evaluateControllerNodeReadiness checks controller-reported node readiness across
// expectedPools, enforcing 100% for monitoring pools and poolMinReadyCount for worker pools.
func evaluateControllerNodeReadiness(
	pools []api.NodePool,
	nodes []api.Node,
	expectedPools map[string]int,
	pct int,
) (int, []unreadyWorker, error) {
	var (
		readyWorkerCount int
		unready          []unreadyWorker
	)
	poolByName := make(map[string]api.NodePool, len(pools))
	for _, p := range pools {
		poolByName[p.Name] = p
	}

	nodesByPoolID := make(map[openapi_types.UUID][]api.Node)
	for _, n := range nodes {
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
		readyInPool := 0
		var poolUnready []unreadyWorker

		for _, n := range poolNodes {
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

	return readyWorkerCount, unready, nil
}

// evaluateTenantNodeReadiness checks tenant Kubernetes Node Ready conditions.
// Control-plane and monitoring nodes must all be Ready; worker pools must meet
// poolMinReadyCount.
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
				unready = append(unready, fmt.Sprintf("%s (missing from tenant cluster)", name))
				continue
			}
			ready, detail := kubernetesNodeReady(node)
			if !ready {
				unready = append(unready, fmt.Sprintf("%s (%s)", name, detail))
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

// filterToleratedNodes removes non-Ready worker nodes from recorded when pct < 100,
// provided every pool still meets poolMinReadyCount. Control-plane and monitoring
// nodes are never filtered out.
func filterToleratedNodes(
	pools []api.NodePool,
	recorded []api.Node,
	tenantNodes []corev1.Node,
	pct int,
) ([]api.Node, error) {
	if pct >= 100 {
		return recorded, nil
	}
	poolByID := make(map[openapi_types.UUID]api.NodePool, len(pools))
	for _, p := range pools {
		poolByID[p.ID] = p
	}
	readyInK8s := make(map[string]bool, len(tenantNodes))
	for i := range tenantNodes {
		if ok, _ := kubernetesNodeReady(&tenantNodes[i]); ok {
			readyInK8s[tenantNodes[i].Name] = true
		}
	}

	readyByPool := make(map[openapi_types.UUID]int)
	filtered := make([]api.Node, 0, len(recorded))
	for _, n := range recorded {
		pool, inPool := poolByID[n.NodePoolID]
		if !inPool || pool.Name == monitoringPoolName {
			filtered = append(filtered, n)
			continue
		}
		if readyInK8s[n.Name] {
			readyByPool[n.NodePoolID]++
			filtered = append(filtered, n)
		}
	}
	for _, p := range pools {
		if p.Name == monitoringPoolName {
			continue
		}
		minReady := minRequiredWorkers(p.DesiredNodeCount, pct)
		if readyByPool[p.ID] < minReady {
			return nil, fmt.Errorf("node pool %q has %d/%d Ready nodes; need at least %d (minWorkerReadyPercent=%d%%)",
				p.Name, readyByPool[p.ID], p.DesiredNodeCount, minReady, pct)
		}
	}
	return filtered, nil
}
