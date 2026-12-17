// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/nvke"
)

// fakeEarlyReplacementClient records each call and returns the rereads and the delete and pool update errors a test sets.
type fakeEarlyReplacementClient struct {
	calls       []string
	listErr     error
	deleteErr   error
	restoreErrs []error
	raiseErr    error
	reread      api.Node
	rereads     map[uuid.UUID]api.Node
	deleteErrs  map[uuid.UUID]error
}

func TestMinWorkerReadyPercentFlagAndValidation(t *testing.T) {
	require.Equal(t, "100", flag.Lookup("e2e.min-worker-ready-percent").DefValue)
	require.Equal(t, "15m0s", flag.Lookup("e2e.worker-readiness-grace").DefValue)

	require.NoError(t, validateMinWorkerReadyPercent(1))
	require.NoError(t, validateMinWorkerReadyPercent(95))
	require.NoError(t, validateMinWorkerReadyPercent(100))
	require.ErrorContains(t, validateMinWorkerReadyPercent(0), "-e2e.min-worker-ready-percent")
	require.ErrorContains(t, validateMinWorkerReadyPercent(-1), "-e2e.min-worker-ready-percent")
	require.ErrorContains(t, validateMinWorkerReadyPercent(101), "-e2e.min-worker-ready-percent")

	require.NoError(t, validateWorkerReadinessGrace(0))
	require.NoError(t, validateWorkerReadinessGrace(15*time.Minute))
	require.ErrorContains(t, validateWorkerReadinessGrace(-time.Second), "-e2e.worker-readiness-grace")
}

func TestEarlyReplaceAfterFlagAndValidation(t *testing.T) {
	t.Log("Testing: the flag is off by default")
	require.Equal(t, "0s", flag.Lookup("e2e.early-replace-after").DefValue)

	t.Log("Testing: off, or shorter than the controller's own timeout, is accepted")
	require.NoError(t, validateEarlyReplaceAfter(0, 0))
	require.NoError(t, validateEarlyReplaceAfter(30*time.Minute, 50*time.Minute))

	t.Log("Testing: negative, or not shorter than the controller's timeout, is refused")
	require.ErrorContains(t, validateEarlyReplaceAfter(-time.Minute, 50*time.Minute), "-e2e.early-replace-after")
	require.ErrorContains(t, validateEarlyReplaceAfter(50*time.Minute, 50*time.Minute), "-e2e.node-provisioning-timeout")
	require.ErrorContains(t, validateEarlyReplaceAfter(30*time.Minute, 0), "-e2e.node-provisioning-timeout")
}

func TestMinRequiredWorkersRoundsUp(t *testing.T) {
	cases := []struct {
		desired int
		pct     int
		want    int
	}{
		{desired: 50, pct: 95, want: 48}, // 47.5 -> 48
		{desired: 20, pct: 95, want: 19}, // exact 19
		{desired: 10, pct: 95, want: 10}, // 9.5 -> 10
		{desired: 1, pct: 95, want: 1},   // 0.95 -> 1
		{desired: 51, pct: 95, want: 49}, // 48.45 -> 49
		{desired: 50, pct: 90, want: 45}, // exact 45
		{desired: 50, pct: 100, want: 50},
		{desired: 0, pct: 95, want: 0},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%d_at_%d%%", tc.desired, tc.pct), func(t *testing.T) {
			require.Equal(t, tc.want, minRequiredWorkers(tc.desired, tc.pct))
		})
	}
}

func TestReadinessGraceGate(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	gate := newReadinessGraceGate(15*time.Minute, t0.Add(time.Hour))

	accept, rem := gate.check(t0, false)
	require.False(t, accept)
	require.Zero(t, rem)

	// Threshold met at t0+10m: must wait full 15m grace window for 100%.
	accept, rem = gate.check(t0.Add(10*time.Minute), true)
	require.False(t, accept)
	require.Equal(t, 15*time.Minute, rem)

	// 14m59s later: still holding for 100%.
	accept, rem = gate.check(t0.Add(24*time.Minute+59*time.Second), true)
	require.False(t, accept)
	require.Equal(t, time.Second, rem)

	// Drops below threshold: resets timer.
	accept, rem = gate.check(t0.Add(25*time.Minute), false)
	require.False(t, accept)
	require.Zero(t, rem)

	// Meets threshold again at t0+30m, then passes after 15m at t0+45m.
	accept, _ = gate.check(t0.Add(30*time.Minute), true)
	require.False(t, accept)
	accept, rem = gate.check(t0.Add(45*time.Minute), true)
	require.True(t, accept)
	require.Zero(t, rem)

	// Near overall deadline with threshold met: accepts instead of timing out.
	nearDeadline := newReadinessGraceGate(15*time.Minute, t0.Add(time.Hour))
	accept, _ = nearDeadline.check(t0.Add(59*time.Minute+56*time.Second), true)
	require.True(t, accept)
}

// TestPerfReadinessFallback holds the perf stream's 120 minute grace against its 140 minute readiness wait at 55 nodes.
func TestPerfReadinessFallback(t *testing.T) {
	const grace, budget = 120 * time.Minute, 140 * time.Minute
	start := time.Date(2026, 12, 14, 10, 20, 0, 0, time.UTC)

	t.Log("Doing: meeting the 95% threshold 5 minutes into the wait while two workers are still pending")
	early := newReadinessGraceGate(grace, start.Add(budget))
	accept, _ := early.check(start.Add(5*time.Minute), true)
	require.False(t, accept)

	t.Log("Testing: it keeps waiting for every worker until 125 minutes in, past the worst-case replacement")
	accept, _ = early.check(start.Add(124*time.Minute+59*time.Second), true)
	require.False(t, accept)
	accept, _ = early.check(start.Add(125*time.Minute), true)
	require.True(t, accept)

	t.Log("Doing: meeting the threshold only 100 minutes in")
	late := newReadinessGraceGate(grace, start.Add(budget))
	accept, _ = late.check(start.Add(100*time.Minute), true)
	require.False(t, accept)

	t.Log("Testing: it takes the threshold at the end of the wait, not before")
	accept, _ = late.check(start.Add(139*time.Minute), true)
	require.False(t, accept)
	accept, _ = late.check(start.Add(budget-4*time.Second), true)
	require.True(t, accept)
}

func TestReadinessGraceGateObserve(t *testing.T) {
	t0 := time.Date(2026, 12, 14, 10, 20, 0, 0, time.UTC)
	gate := newReadinessGraceGate(15*time.Minute, t0.Add(time.Hour))
	surplus := fmt.Errorf("%w: controller node pool %q reports %d nodes; want %d", errNodePoolSurplus, "workers", 51, 50)

	t.Log("Doing: meeting the threshold, then polling a pool that lists 51 of 50 rows when the grace window ends")
	accept, _ := gate.observe(t0, nil)
	require.False(t, accept)
	accept, _ = gate.observe(t0.Add(15*time.Minute), surplus)

	t.Log("Testing: the surplus poll is never accepted and keeps the window started at the threshold")
	require.False(t, accept)
	require.Equal(t, t0, gate.thresholdMetAt)

	t.Log("Doing: polling once the surplus row is gone")
	accept, _ = gate.observe(t0.Add(16*time.Minute), nil)

	t.Log("Testing: readiness is accepted without waiting out a new window")
	require.True(t, accept)

	t.Log("Doing: polling with any other readiness error")
	accept, _ = gate.observe(t0.Add(17*time.Minute), errors.New(`controller does not report expected node pool "workers"`))

	t.Log("Testing: the window restarts")
	require.False(t, accept)
	require.True(t, gate.thresholdMetAt.IsZero())
}

func TestEffectiveKapsBenchWorkers(t *testing.T) {
	tests := []struct {
		name           string
		ready, workers int
		rejectSurplus  bool
		err            string
	}{
		{name: "a recorded Ready count below the request", ready: 48, workers: 48, rejectSurplus: true},
		{name: "no recorded Ready count", ready: 0, workers: 50, rejectSurplus: true},
		{name: "a recorded Ready count above the request with early replacement on", ready: 51, rejectSurplus: true, err: "51 Ready workers; the tenant requested 50"},
		{name: "a recorded Ready count above the request with early replacement off", ready: 51, workers: 51},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Logf("Doing: choosing kaps-bench's worker count for 50 requested and %d Ready, early replacement on: %t", tt.ready, tt.rejectSurplus)
			workers, err := effectiveKapsBenchWorkers(50, tt.ready, tt.rejectSurplus)

			t.Log("Testing: the count is the Ready one or the request, and above the request only with early replacement off")
			if tt.err != "" {
				require.EqualError(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.workers, workers)
		})
	}
}

func TestEvaluateControllerNodeReadiness(t *testing.T) {
	workerPoolID := uuid.New()
	monPoolID := uuid.New()
	pools := []api.NodePool{
		{ID: workerPoolID, Name: "workers", DesiredNodeCount: 50},
		{ID: monPoolID, Name: monitoringPoolName, DesiredNodeCount: 2},
	}
	expected := map[string]int{"workers": 50, monitoringPoolName: 2}

	makeNodes := func(readyWorkers, readyMon int) []api.Node {
		nodes := make([]api.Node, 0, 52)
		for i := range 50 {
			status := api.ConditionStatusFalse
			if i < readyWorkers {
				status = api.ConditionStatusTrue
			}
			nodes = append(nodes, api.Node{
				Name:       fmt.Sprintf("w-%02d", i),
				NodePoolID: workerPoolID,
				Conditions: api.NodeConditions{
					KubernetesReady: api.Condition{Status: status, Message: "not ready"},
				},
			})
		}
		for i := range 2 {
			status := api.ConditionStatusFalse
			if i < readyMon {
				status = api.ConditionStatusTrue
			}
			nodes = append(nodes, api.Node{
				Name:       fmt.Sprintf("m-%02d", i),
				NodePoolID: monPoolID,
				Conditions: api.NodeConditions{
					KubernetesReady: api.Condition{Status: status, Message: "not ready"},
				},
			})
		}
		return nodes
	}

	t.Run("accepts 48/50 workers at 95% when monitoring is 100% ready", func(t *testing.T) {
		readyCount, unready, err := evaluateControllerNodeReadiness(pools, makeNodes(48, 2), nil, expected, 95, true)
		require.NoError(t, err)
		require.Equal(t, 48, readyCount)
		require.Len(t, unready, 2)
		require.Equal(t, "w-48", unready[0].Name)
		require.Equal(t, "w-49", unready[1].Name)
	})

	t.Run("rejects 47/50 workers at 95%", func(t *testing.T) {
		_, _, err := evaluateControllerNodeReadiness(pools, makeNodes(47, 2), nil, expected, 95, true)
		require.ErrorContains(t, err, "47/50 ready nodes; need at least 48")
	})

	t.Run("rejects unready monitoring node even when workers meet threshold", func(t *testing.T) {
		_, _, err := evaluateControllerNodeReadiness(pools, makeNodes(50, 1), nil, expected, 95, true)
		require.ErrorContains(t, err, `node pool "monitoring" has 1/2 ready nodes; need at least 2`)
	})

	t.Run("leaves out only the workers the suite removed early", func(t *testing.T) {
		t.Log("Doing: listing 50 Ready workers beside a worker removed early and one the controller is recycling, both deleting")
		deleting := api.NodeConditions{Deleting: api.Condition{Status: api.ConditionStatusTrue}, KubernetesReady: api.Condition{Status: api.ConditionStatusFalse}}
		removedEarly := api.Node{ID: uuid.New(), Name: "w-7200", NodePoolID: workerPoolID, Conditions: deleting}
		recycled := api.Node{ID: uuid.New(), Name: "w-7201", NodePoolID: workerPoolID, Conditions: deleting}
		nodes := append(makeNodes(50, 2), removedEarly, recycled)
		readyCount, unready, err := evaluateControllerNodeReadiness(pools, nodes, map[uuid.UUID]bool{removedEarly.ID: true}, expected, 95, true)

		t.Log("Testing: the worker removed early is not counted, and the recycled one is still named unready")
		require.NoError(t, err)
		require.Equal(t, 50, readyCount)
		require.Len(t, unready, 1)
		require.Equal(t, "w-7201", unready[0].Name)
	})

	t.Run("rejects a worker pool with more workers than desired", func(t *testing.T) {
		t.Log("Doing: listing 51 Ready workers and one unready worker for a pool that wants 50")
		ready := api.Node{ID: uuid.New(), Name: "w-7202", NodePoolID: workerPoolID, Conditions: api.NodeConditions{
			KubernetesReady: api.Condition{Status: api.ConditionStatusTrue},
		}}
		unready := api.Node{ID: uuid.New(), Name: "w-7203", NodePoolID: workerPoolID}
		readyCount, unreadyWorkers, err := evaluateControllerNodeReadiness(pools, append(makeNodes(50, 2), ready, unready), nil, expected, 95, true)

		t.Log("Testing: readiness fails with the surplus error and still returns the 51 Ready workers and the unready one")
		require.ErrorIs(t, err, errNodePoolSurplus)
		require.ErrorContains(t, err, `controller node pool "workers" reports 52 nodes; want 50`)
		require.Equal(t, 51, readyCount)
		require.Len(t, unreadyWorkers, 1)
		require.Equal(t, "w-7203", unreadyWorkers[0].Name)
	})

	t.Run("leaves out a row the controller is deleting", func(t *testing.T) {
		t.Log("Doing: listing 50 Ready workers beside a claimed worker the controller is deleting")
		deleting := api.Node{ID: uuid.New(), Name: "w-7204", NodePoolID: workerPoolID, Conditions: api.NodeConditions{
			ProvisioningClaimed: api.Condition{Status: api.ConditionStatusTrue},
			Deleting:            api.Condition{Status: api.ConditionStatusTrue},
		}}
		readyCount, _, err := evaluateControllerNodeReadiness(pools, append(makeNodes(50, 2), deleting), nil, expected, 95, true)

		t.Log("Testing: the row being deleted is no surplus, so 50 of 50 Ready workers pass")
		require.NoError(t, err)
		require.Equal(t, 50, readyCount)
	})

	t.Run("rejects a surplus row no provisioning workflow claimed yet, only with early replacement on", func(t *testing.T) {
		t.Log("Doing: listing 50 Ready workers beside an unclaimed Pending row the scheduler may still claim, with early replacement on")
		pending := api.Node{ID: uuid.New(), Name: "w-7205", NodePoolID: workerPoolID, Conditions: api.NodeConditions{
			Pending: api.Condition{Status: api.ConditionStatusTrue},
		}}
		_, _, err := evaluateControllerNodeReadiness(pools, append(makeNodes(50, 2), pending), nil, expected, 95, true)

		t.Log("Testing: the Pending row counts, so readiness fails with the surplus error")
		require.ErrorIs(t, err, errNodePoolSurplus)
		require.ErrorContains(t, err, `controller node pool "workers" reports 51 nodes; want 50`)

		t.Log("Doing: listing the same pool with early replacement off, as a rollout with surge leaves it")
		readyCount, _, err := evaluateControllerNodeReadiness(pools, append(makeNodes(50, 2), pending), nil, expected, 95, false)

		t.Log("Testing: the extra row is no error, so 50 of 50 Ready workers pass")
		require.NoError(t, err)
		require.Equal(t, 50, readyCount)
	})

	t.Run("a threshold miss beside a surplus is no surplus error", func(t *testing.T) {
		monitoringSurplus := api.Node{ID: uuid.New(), Name: "m-02", NodePoolID: monPoolID, Conditions: api.NodeConditions{
			KubernetesReady: api.Condition{Status: api.ConditionStatusTrue},
		}}
		workerSurplus := api.Node{ID: uuid.New(), Name: "w-7206", NodePoolID: workerPoolID}
		tests := []struct {
			name  string
			nodes []api.Node
			want  string
		}{
			{
				name:  "surplus in monitoring, 47 of 50 workers Ready",
				nodes: append(makeNodes(47, 2), monitoringSurplus),
				want:  `node pool "workers" has 47/50 ready nodes; need at least 48`,
			},
			{
				name:  "51 worker rows with 46 Ready",
				nodes: append(makeNodes(46, 2), workerSurplus),
				want:  `node pool "workers" has 46/50 ready nodes; need at least 48`,
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Log("Doing: evaluating a pool that misses the 95% threshold while a pool lists more rows than it wants")
				_, _, err := evaluateControllerNodeReadiness(pools, tt.nodes, nil, expected, 95, true)

				t.Log("Testing: the threshold error comes alone, so the poll restarts the grace window")
				require.ErrorContains(t, err, tt.want)
				require.NotErrorIs(t, err, errNodePoolSurplus)
				gate := newReadinessGraceGate(15*time.Minute, time.Time{})
				gate.thresholdMetAt = time.Date(2026, 12, 14, 10, 20, 0, 0, time.UTC)
				accept, _ := gate.observe(gate.thresholdMetAt.Add(time.Minute), err)
				require.False(t, accept)
				require.True(t, gate.thresholdMetAt.IsZero())
			})
		}
	})
}

func TestEvaluateTenantNodeReadiness(t *testing.T) {
	k8sNode := func(name string, ready bool) corev1.Node {
		status := corev1.ConditionFalse
		if ready {
			status = corev1.ConditionTrue
		}
		return corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Status: corev1.NodeStatus{
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: status}},
			},
		}
	}

	expectedByPool := map[string][]string{
		"workers":          {"w-0", "w-1", "w-2", "w-3", "w-4", "w-5", "w-6", "w-7", "w-8", "w-9", "w-10", "w-11", "w-12", "w-13", "w-14", "w-15", "w-16", "w-17", "w-18", "w-19"},
		monitoringPoolName: {"m-0", "m-1"},
	}
	desiredByPool := map[string]int{"workers": 20, monitoringPoolName: 2}
	cpNames := []string{"cp-0"}

	nodes := make([]corev1.Node, 0, 23)
	nodes = append(nodes, k8sNode("cp-0", true), k8sNode("m-0", true), k8sNode("m-1", true))
	for i := range 19 {
		nodes = append(nodes, k8sNode(fmt.Sprintf("w-%d", i), true))
	}
	nodes = append(nodes, k8sNode("w-19", false))

	readyNames, readyWorkers, unready, err := evaluateTenantNodeReadiness(expectedByPool, desiredByPool, cpNames, nodes, 95)
	require.NoError(t, err)
	require.Equal(t, 19, readyWorkers)
	require.Len(t, readyNames, 22) // 1 cp + 2 mon + 19 workers
	require.Equal(t, []string{"w-19"}, unready)
}

func TestSiteValidationExcludesToleratedWorkers(t *testing.T) {
	tolerated := map[string]bool{"w-19": true}
	nodes := []corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "w-0"},
			Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "w-19"},
			Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}},
		},
	}

	filtered, excluded := filterOutToleratedK8sNodes(nodes, tolerated)
	require.Equal(t, 1, excluded)
	require.Empty(t, nodeProblems(filtered, nil))

	ds := []appsv1.DaemonSet{{
		ObjectMeta: metav1.ObjectMeta{Namespace: "kube-system", Name: "kube-proxy", Generation: 1},
		Status: appsv1.DaemonSetStatus{
			ObservedGeneration:     1,
			DesiredNumberScheduled: 20,
			NumberReady:            19,
			NumberAvailable:        19,
		},
	}}
	require.Empty(t, workloadProblemsWithToleratedNodes(nil, nil, nil, ds, 1))
	require.NotEmpty(t, workloadProblemsWithToleratedNodes(nil, nil, nil, ds, 0))
}

func TestTPMAgentIDsWithToleratedWorkers(t *testing.T) {
	machine := func(name, path string, controlPlane bool) unstructured.Unstructured {
		m := unstructured.Unstructured{}
		m.SetName(name)
		if path != "" {
			m.SetAnnotations(map[string]string{spireAgentIDPathAnnotation: path})
		}
		if controlPlane {
			m.SetLabels(map[string]string{"cluster.x-k8s.io/control-plane": ""})
		}
		return m
	}

	t.Run("exempts only named tolerated worker machines", func(t *testing.T) {
		machines := []unstructured.Unstructured{
			machine("cp-0", "/spire/agent/tpm/cp0", true),
			machine("w-0", "/spire/agent/tpm/w0", false),
			machine("w-1", "", false),
			machine("w-2", "", false),
		}
		ids, skipped, err := tpmAgentIDsWithToleratedWorkers("example.org", machines, 4, map[string]bool{"w-1": true, "w-2": true}, nil)
		require.NoError(t, err)
		require.Len(t, ids, 2)
		require.Equal(t, []string{"w-1", "w-2"}, skipped)
	})

	t.Run("rejects unattested non-tolerated worker or monitoring machine", func(t *testing.T) {
		machines := []unstructured.Unstructured{
			machine("cp-0", "/spire/agent/tpm/cp0", true),
			machine("m-0", "", false),
			machine("w-1", "/spire/agent/tpm/w1", false),
		}
		_, _, err := tpmAgentIDsWithToleratedWorkers("example.org", machines, 3, map[string]bool{"w-1": true}, nil)
		require.ErrorContains(t, err, "Machine m-0")
	})

	t.Run("rejects unattested control-plane machine even if named", func(t *testing.T) {
		machines := []unstructured.Unstructured{
			machine("cp-0", "", true),
			machine("w-0", "/spire/agent/tpm/w0", false),
		}
		_, _, err := tpmAgentIDsWithToleratedWorkers("example.org", machines, 2, map[string]bool{"cp-0": true}, nil)
		require.ErrorContains(t, err, "Machine cp-0")
	})

	removed := nodeReplacements{early: []*earlyReplacement{
		{stuck: []api.Node{{Name: "w-7200"}}, removed: map[uuid.UUID]bool{uuid.Nil: true}},
		{stuck: []api.Node{{Name: "w-7201"}}, restored: true},
	}}

	t.Run("drops the Machine of a worker removed early and attests every other node", func(t *testing.T) {
		t.Log("Doing: listing every Machine of a 3-node tenant, its replacement included, beside the Machine of the worker removed early")
		machines := []unstructured.Unstructured{
			machine("cp-0", "/spire/agent/tpm/cp0", true),
			machine("w-7199", "/spire/agent/tpm/w7199", false),
			machine("w-7200", "", false),
			machine("w-7300", "/spire/agent/tpm/w7300", false),
		}
		ids, skipped, err := tpmAgentIDsWithToleratedWorkers("example.org", machines, 3, nil, removed.removedEarlyNames())

		t.Log("Testing: the removed worker's Machine is left out, so the other three meet the exact count")
		require.NoError(t, err)
		require.Len(t, ids, 3)
		require.Empty(t, skipped)
	})

	t.Run("a missing Machine fails even after the removed worker's Machine is gone", func(t *testing.T) {
		t.Log("Doing: listing a 3-node tenant whose removed worker's Machine is gone and whose replacement has none")
		machines := []unstructured.Unstructured{
			machine("cp-0", "/spire/agent/tpm/cp0", true),
			machine("w-7199", "/spire/agent/tpm/w7199", false),
		}
		_, _, err := tpmAgentIDsWithToleratedWorkers("example.org", machines, 3, nil, removed.removedEarlyNames())

		t.Log("Testing: the removed worker lowers no requirement, so the count is still exact")
		require.ErrorContains(t, err, "2 CAPI Machines for the cluster; want one per node, 3")
	})
}

func TestStillUnreadyToleratedWorkers(t *testing.T) {
	tolerated := map[string]bool{
		"w-missing":   true,
		"w-notready":  true,
		"w-recovered": true,
	}
	nodes := []corev1.Node{
		{
			ObjectMeta: metav1.ObjectMeta{Name: "w-notready"},
			Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Name: "w-recovered"},
			Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
		},
	}

	got := stillUnreadyToleratedWorkers(tolerated, nodes)
	require.Equal(t, map[string]bool{"w-missing": true, "w-notready": true}, got)
}

func TestNodeReplacements(t *testing.T) {
	const timeout = 40 * time.Minute
	created := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	controlPlane := api.Node{ID: uuid.New(), Name: "cp-1", ControlPlane: true, Nico: &api.NicoNodeProvider{InstanceID: "4b1f0c2e-77a9-4c3d-9e58-0a6d2f913b7c"}}
	healthy := api.Node{ID: uuid.New(), Name: "w-1201", Nico: &api.NicoNodeProvider{InstanceID: "c83e5a19-2f4b-4d70-b6e1-95d0a7c4f218"}}
	stuck := api.Node{ID: uuid.New(), Name: "w-3800"}
	allocated := stuck
	allocated.Nico = &api.NicoNodeProvider{InstanceID: "7f3c2a10-5b9e-4d21-9c47-1e8a6f0b2d35"}
	const machineID = "fm100htes3ucb2v6eaqo6kugohkhqgq5ftg6ef8rhra79og0om38ip6gfv0"
	booted := stuck
	booted.Nico = &api.NicoNodeProvider{InstanceID: "7f3c2a10-5b9e-4d21-9c47-1e8a6f0b2d35", MachineID: machineID}
	replacement := api.Node{ID: uuid.New(), Name: "w-5547"}
	listErr := fmt.Errorf("listing nodes for cluster %s: unexpected status 503 Service Unavailable", uuid.New())

	t.Run("nothing replaced, reported once", func(t *testing.T) {
		t.Log("Doing: listing a tenant from its create whose nodes all stay, then reporting it from the readiness pass")
		r := nodeReplacements{start: created}
		r.record([]api.Node{controlPlane, healthy, stuck}, created.Add(time.Minute))
		got, ok := r.report([]api.Node{controlPlane, healthy, allocated}, nil, created.Add(30*time.Minute), timeout)

		t.Log("Testing: the entry says no node was replaced")
		require.True(t, ok)
		require.Equal(t, "replaced nodes: 0", got)

		t.Log("Doing: reporting again, as the readiness spec's cleanup does when a later check in it fails")
		got, ok = r.report([]api.Node{controlPlane, healthy, allocated}, nil, created.Add(35*time.Minute), timeout)

		t.Log("Testing: no second entry is written")
		require.False(t, ok)
		require.Empty(t, got)
	})

	t.Run("a worker replaced during the create wait, reported from a failed spec", func(t *testing.T) {
		t.Log("Doing: listing a worker before Forge allocates its instance, once it has one, once it has a machine, after the controller removed it, and its replacement")
		r := nodeReplacements{start: created}
		r.record([]api.Node{controlPlane, healthy, stuck}, created.Add(time.Minute))
		r.record([]api.Node{controlPlane, healthy, allocated}, created.Add(2*time.Minute))
		for minute := 3; minute <= 41; minute++ {
			worker := allocated
			if minute >= 20 {
				worker = booted
			}
			r.record([]api.Node{controlPlane, healthy, worker}, created.Add(time.Duration(minute)*time.Minute))
		}
		r.record([]api.Node{controlPlane, healthy}, created.Add(42*time.Minute))
		r.record([]api.Node{controlPlane, healthy, replacement}, created.Add(43*time.Minute))

		t.Log("Doing: reporting from the create spec's cleanup, whose final listing fails")
		got, ok := r.report(nil, listErr, created.Add(44*time.Minute), timeout)

		t.Log("Testing: the entry names the removed worker with its last instance and the machine a later listing showed, its replacement, and the uncovered last minute")
		require.True(t, ok)
		require.Equal(t,
			"replaced nodes: 1, w-3800 (instance 7f3c2a10-5b9e-4d21-9c47-1e8a6f0b2d35, machine "+machineID+"); "+
				"replacements: w-5547 (instance unknown, machine unknown); "+
				"the final listing failed ("+listErr.Error()+"), so a node replaced after the last listing may be missing",
			got)

		t.Log("Doing: reporting again from the readiness spec")
		_, ok = r.report([]api.Node{controlPlane, healthy, replacement}, nil, created.Add(60*time.Minute), timeout)

		t.Log("Testing: the tenant keeps its one entry")
		require.False(t, ok)
	})

	t.Run("a worker the controller is still deleting counts once", func(t *testing.T) {
		deleting := allocated
		deleting.Conditions.Deleting = api.Condition{Status: api.ConditionStatusTrue, Message: "Node provisioning exceeded timeout of 50m0s"}

		t.Log("Doing: reporting a tenant whose final listing still holds the worker the controller is deleting, listed with its machine only at first")
		r := nodeReplacements{start: created}
		for minute := 1; minute <= 50; minute++ {
			worker := allocated
			if minute <= 25 {
				worker = booted
			}
			r.record([]api.Node{controlPlane, healthy, worker}, created.Add(time.Duration(minute)*time.Minute))
		}
		got, ok := r.report([]api.Node{controlPlane, healthy, deleting}, nil, created.Add(51*time.Minute), timeout)

		t.Log("Testing: the entry names it as being deleted by the controller without counting it replaced, and keeps the machine the later listings lacked")
		require.True(t, ok)
		require.Equal(t, "replaced nodes: 0; being deleted by the controller: w-3800 (instance 7f3c2a10-5b9e-4d21-9c47-1e8a6f0b2d35, machine "+machineID+"); replacements: none", got)

		t.Log("Doing: listing the same worker deleting, then gone, then its replacement")
		r = nodeReplacements{start: created}
		for minute := 1; minute <= 79; minute++ {
			worker := allocated
			if minute > 50 {
				worker = deleting
			}
			r.record([]api.Node{controlPlane, healthy, worker}, created.Add(time.Duration(minute)*time.Minute))
		}
		r.record([]api.Node{controlPlane, healthy}, created.Add(80*time.Minute))
		got, _ = r.report([]api.Node{controlPlane, healthy, replacement}, nil, created.Add(81*time.Minute), timeout)

		t.Log("Testing: it is counted once, by its last instance, beside its replacement")
		require.Equal(t, "replaced nodes: 1, w-3800 (instance 7f3c2a10-5b9e-4d21-9c47-1e8a6f0b2d35, machine unknown); replacements: w-5547 (instance unknown, machine unknown)", got)
	})

	t.Run("a run that fell back to the threshold says so", func(t *testing.T) {
		t.Log("Doing: listing a worker that got its machine and never came up, then accepting 49 of 50 Ready workers")
		r := nodeReplacements{start: created}
		for minute := 1; minute <= 140; minute++ {
			r.record([]api.Node{controlPlane, healthy, booted}, created.Add(time.Duration(minute)*time.Minute))
		}
		r.fellBackToThreshold(49, 50, []unreadyWorker{{Name: "w-3800", Pool: "worker", NodeID: stuck.ID.String(), Reason: "KubernetesReady=False"}})
		got, _ := r.report([]api.Node{controlPlane, healthy, booted}, nil, created.Add(141*time.Minute), timeout)

		t.Log("Testing: the entry names the fallback, the real count and the worker with its instance and machine")
		require.Equal(t, "replaced nodes: 0; fell back to threshold: 49/50 workers Ready; never came up: w-3800 (instance 7f3c2a10-5b9e-4d21-9c47-1e8a6f0b2d35, machine "+machineID+")", got)

		t.Log("Doing: accepting the threshold without a worker the final listing is the first to show")
		late := api.Node{ID: uuid.New(), Name: "w-6120", Nico: &api.NicoNodeProvider{
			InstanceID: "2d8e6b40-1c7f-4a93-b5e2-7f04c9a1d3e6", MachineID: "fm100htb7lq2m0c4ve8ruf1kd6n9a3p5s2xg7j0h4yw6tz8e1oq3ic5r9b0",
		}}
		r = nodeReplacements{start: created}
		for minute := 1; minute <= 140; minute++ {
			r.record([]api.Node{controlPlane, healthy}, created.Add(time.Duration(minute)*time.Minute))
		}
		r.fellBackToThreshold(1, 2, []unreadyWorker{{Name: "w-6120", Pool: "worker", NodeID: late.ID.String(), Reason: "KubernetesReady=False"}})
		got, _ = r.report([]api.Node{controlPlane, healthy, late}, nil, created.Add(141*time.Minute), timeout)

		t.Log("Testing: the worker is named with the ids the final listing gave it")
		require.Equal(t, "replaced nodes: 0; fell back to threshold: 1/2 workers Ready; never came up: "+
			"w-6120 (instance 2d8e6b40-1c7f-4a93-b5e2-7f04c9a1d3e6, machine fm100htb7lq2m0c4ve8ruf1kd6n9a3p5s2xg7j0h4yw6tz8e1oq3ic5r9b0)", got)
	})

	t.Run("windows the listings did not cover are named, never a bare 0", func(t *testing.T) {
		t.Log("Doing: reporting a tenant whose nodes were never listed")
		var never nodeReplacements
		got, _ := never.report(nil, listErr, created, timeout)

		t.Log("Testing: the count is unknown")
		require.Equal(t, "replaced nodes: unknown, the tenant's nodes were never listed; the final listing failed ("+listErr.Error()+"), so a node replaced after the last listing may be missing", got)

		t.Log("Doing: counting a reused tenant from the readiness wait only")
		var reused nodeReplacements
		got, _ = reused.report([]api.Node{controlPlane, healthy}, nil, created, timeout)

		t.Log("Testing: the entry says the create wait was not counted")
		require.Equal(t, "replaced nodes: 0; counted from the readiness wait, so a node replaced during the create wait is missing", got)

		t.Log("Doing: listing a tenant whose listings failed for 49 minutes in a row")
		gapped := nodeReplacements{start: created}
		gapped.record([]api.Node{controlPlane, healthy}, created.Add(time.Minute))
		got, _ = gapped.report([]api.Node{controlPlane, healthy}, nil, created.Add(50*time.Minute), timeout)

		t.Log("Testing: the entry names the gap that exceeds the timeout")
		require.Equal(t, "replaced nodes: 0; listings were up to 49m0s apart, longer than the 40m0s timeout, so a node replaced between two may be missing", got)
	})

	t.Run("a surplus row of a batch's raise deleted after the shrink back is no controller replacement", func(t *testing.T) {
		pool := uuid.New()
		removedAt := created.Add(36 * time.Minute)
		stuck := api.Node{ID: uuid.New(), Name: "w-7200", NodePoolID: pool, Conditions: api.NodeConditions{
			Provisioning: api.Condition{Status: api.ConditionStatusTrue, LastTransitionTime: created.Add(5 * time.Minute)},
		}}
		peer := api.Node{ID: uuid.New(), Name: "w-7199", NodePoolID: pool}
		deleting := stuck
		deleting.Conditions.Deleting.Status = api.ConditionStatusTrue
		claimed := api.Node{ID: uuid.New(), Name: "w-7300", NodePoolID: pool, Conditions: api.NodeConditions{
			ProvisioningClaimed: api.Condition{Status: api.ConditionStatusTrue},
		}}
		surplus := api.Node{ID: uuid.New(), Name: "w-7301", NodePoolID: pool}
		e := &earlyReplacement{
			stuck: []api.Node{stuck}, pool: "workers", desired: 50, removed: map[uuid.UUID]bool{stuck.ID: true},
			before: map[uuid.UUID]bool{stuck.ID: true, peer.ID: true}, removedAt: removedAt, raised: 51,
		}
		r := nodeReplacements{start: created, early: []*earlyReplacement{e}}

		t.Log("Doing: listing the pool with the batch's claimed new node and an unclaimed Pending row, then shrinking back")
		r.record([]api.Node{controlPlane, peer, stuck}, created.Add(30*time.Minute))
		raised := []api.Node{controlPlane, peer, deleting, claimed, surplus}
		r.record(raised, created.Add(38*time.Minute))
		require.True(t, e.settle(raised, created.Add(38*time.Minute)))
		e.restored = true

		t.Log("Doing: reporting once the controller deleted the stuck worker and the surplus row")
		got, _ := r.report([]api.Node{controlPlane, peer, claimed}, nil, created.Add(50*time.Minute), timeout)

		t.Log("Testing: neither row counts as a controller replacement, and the worker is named once under the suite's batch")
		require.Equal(t, "replaced nodes: 0; replaced early by the suite: w-7200 (pool workers raised to 51, instance unknown, machine unknown, "+
			`provisioning since 2026-12-14T10:05:00Z, declared stuck at 2026-12-14T10:36:00Z, nodeAgentReady "", provisioning "") by w-7300 (not Ready)`, got)
	})

	t.Run("a batch's new node after the shrink back", func(t *testing.T) {
		pool := uuid.New()
		stuck := api.Node{ID: uuid.New(), Name: "w-7200", NodePoolID: pool, Conditions: api.NodeConditions{
			Provisioning: api.Condition{Status: api.ConditionStatusTrue, LastTransitionTime: created.Add(5 * time.Minute)},
		}}
		peer := api.Node{ID: uuid.New(), Name: "w-7199", NodePoolID: pool}
		claimed := api.Node{ID: uuid.New(), Name: "w-7300", NodePoolID: pool, Conditions: api.NodeConditions{
			ProvisioningClaimed: api.Condition{Status: api.ConditionStatusTrue},
		}}
		deleting := claimed
		deleting.Conditions.Deleting.Status = api.ConditionStatusTrue
		newer := api.Node{ID: uuid.New(), Name: "w-7400", NodePoolID: pool}
		batch := func(t *testing.T) nodeReplacements {
			t.Helper()
			e := &earlyReplacement{
				stuck: []api.Node{stuck}, pool: "workers", desired: 50, removed: map[uuid.UUID]bool{stuck.ID: true},
				before: map[uuid.UUID]bool{stuck.ID: true, peer.ID: true}, removedAt: created.Add(36 * time.Minute), raised: 51,
			}
			r := nodeReplacements{start: created, early: []*earlyReplacement{e}}
			r.record([]api.Node{controlPlane, peer, stuck}, created.Add(30*time.Minute))
			raised := []api.Node{controlPlane, peer, claimed}
			r.record(raised, created.Add(38*time.Minute))
			require.True(t, e.settle(raised, created.Add(38*time.Minute)))
			e.restored = true
			return r
		}
		const early = "replaced early by the suite: w-7200 (pool workers raised to 51, instance unknown, machine unknown, " +
			`provisioning since 2026-12-14T10:05:00Z, declared stuck at 2026-12-14T10:36:00Z, nodeAgentReady "", provisioning "") by w-7300 `

		t.Run("while it is being deleted", func(t *testing.T) {
			t.Log("Doing: reporting once the controller is deleting the batch's claimed new node")
			r := batch(t)
			got, _ := r.report([]api.Node{controlPlane, peer, deleting}, nil, created.Add(50*time.Minute), timeout)

			t.Log("Testing: the new node is named as being deleted by the controller, and the batch line says so")
			require.Equal(t, "replaced nodes: 0; being deleted by the controller: w-7300 (instance unknown, machine unknown); replacements: none; "+
				early+"(being deleted by the controller)", got)
		})

		t.Run("once it is gone", func(t *testing.T) {
			t.Log("Doing: reporting once the controller deleted the batch's claimed new node and listed another")
			r := batch(t)
			got, _ := r.report([]api.Node{controlPlane, peer, newer}, nil, created.Add(50*time.Minute), timeout)

			t.Log("Testing: the new node counts as replaced by the controller beside its replacement, and the batch line says it was deleted")
			require.Equal(t, "replaced nodes: 1, w-7300 (instance unknown, machine unknown); replacements: w-7400 (instance unknown, machine unknown); "+
				early+"(deleted by the controller)", got)
		})

		t.Run("while the controller replaces another worker", func(t *testing.T) {
			t.Log("Doing: listing a worker the controller removes in the same listing that first shows the batch's new node, then its replacement")
			other := api.Node{ID: uuid.New(), Name: "w-7198", NodePoolID: pool}
			backfill := api.Node{ID: uuid.New(), Name: "w-7401", NodePoolID: pool}
			e := &earlyReplacement{
				stuck: []api.Node{stuck}, pool: "workers", desired: 50, removed: map[uuid.UUID]bool{stuck.ID: true},
				before: map[uuid.UUID]bool{stuck.ID: true, peer.ID: true, other.ID: true}, removedAt: created.Add(36 * time.Minute), raised: 51,
			}
			r := nodeReplacements{start: created, early: []*earlyReplacement{e}}
			r.record([]api.Node{controlPlane, peer, other, stuck}, created.Add(30*time.Minute))
			raised := []api.Node{controlPlane, peer, claimed}
			r.record(raised, created.Add(38*time.Minute))
			require.True(t, e.settle(raised, created.Add(38*time.Minute)))
			e.restored = true
			got, _ := r.report([]api.Node{controlPlane, peer, claimed, backfill}, nil, created.Add(50*time.Minute), timeout)

			t.Log("Testing: only the controller's own replacement is listed, never the batch's new node")
			require.Equal(t, "replaced nodes: 1, w-7198 (instance unknown, machine unknown); replacements: w-7401 (instance unknown, machine unknown); "+
				early+"(not Ready)", got)
		})

		t.Run("a later backfill once only the suite removed a worker", func(t *testing.T) {
			t.Log("Doing: listing a new row after the shrink back, then a worker the controller removes")
			backfill := api.Node{ID: uuid.New(), Name: "w-7500", NodePoolID: pool}
			r := batch(t)
			r.record([]api.Node{controlPlane, peer, claimed, backfill}, created.Add(45*time.Minute))
			got, _ := r.report([]api.Node{controlPlane, claimed, backfill}, nil, created.Add(50*time.Minute), timeout)

			t.Log("Testing: the row listed before the controller's removal is not its replacement")
			require.Equal(t, "replaced nodes: 1, w-7199 (instance unknown, machine unknown); replacements: none; "+early+"(not Ready)", got)
		})

		t.Run("a later backfill once the nodeset deleted an unclaimed surplus row", func(t *testing.T) {
			t.Log("Doing: listing the raise with an unclaimed Pending row, its removal after the shrink back, a new row, then a worker the controller removes")
			surplus := api.Node{ID: uuid.New(), Name: "w-7301", NodePoolID: pool}
			backfill := api.Node{ID: uuid.New(), Name: "w-7500", NodePoolID: pool}
			e := &earlyReplacement{
				stuck: []api.Node{stuck}, pool: "workers", desired: 50, removed: map[uuid.UUID]bool{stuck.ID: true},
				before: map[uuid.UUID]bool{stuck.ID: true, peer.ID: true}, removedAt: created.Add(36 * time.Minute), raised: 51,
			}
			r := nodeReplacements{start: created, early: []*earlyReplacement{e}}
			r.record([]api.Node{controlPlane, peer, stuck}, created.Add(30*time.Minute))
			raised := []api.Node{controlPlane, peer, claimed, surplus}
			r.record(raised, created.Add(38*time.Minute))
			require.True(t, e.settle(raised, created.Add(38*time.Minute)))
			e.restored = true
			r.record([]api.Node{controlPlane, peer, claimed}, created.Add(40*time.Minute))
			r.record([]api.Node{controlPlane, peer, claimed, backfill}, created.Add(45*time.Minute))
			got, _ := r.report([]api.Node{controlPlane, claimed, backfill}, nil, created.Add(50*time.Minute), timeout)

			t.Log("Testing: the row listed before the controller's removal is not its replacement")
			require.Equal(t, "replaced nodes: 1, w-7199 (instance unknown, machine unknown); replacements: none; "+early+"(not Ready)", got)
		})

		t.Run("once a later batch removed it early", func(t *testing.T) {
			t.Log("Doing: declaring the batch's new node stuck in a second batch that removes it and claims w-7310")
			stuckAgain := claimed
			stuckAgain.Conditions.Provisioning = api.Condition{Status: api.ConditionStatusTrue, LastTransitionTime: created.Add(40 * time.Minute)}
			second := api.Node{ID: uuid.New(), Name: "w-7310", NodePoolID: pool}
			r := batch(t)
			r.early = append(r.early, &earlyReplacement{
				stuck: []api.Node{stuckAgain}, pool: "workers", desired: 50, removed: map[uuid.UUID]bool{claimed.ID: true},
				removedAt: created.Add(60 * time.Minute), raised: 51, replacements: []api.Node{second}, restored: true,
			})
			r.record([]api.Node{controlPlane, peer, claimed, second}, created.Add(62*time.Minute))
			got, _ := r.report([]api.Node{controlPlane, peer, second}, nil, created.Add(70*time.Minute), timeout)

			t.Log("Testing: the first batch says the suite replaced its new node, and the second batch names it")
			require.Equal(t, "replaced nodes: 0; "+early+"(replaced early by the suite), "+
				"w-7300 (pool workers raised to 51, instance unknown, machine unknown, provisioning since 2026-12-14T10:40:00Z, declared stuck at 2026-12-14T11:00:00Z, "+
				`nodeAgentReady "", provisioning "") by w-7310 (not Ready)`, got)
		})
	})

	t.Run("each node pool opens its own controller-replacement window", func(t *testing.T) {
		workerPool, monitoringPool := uuid.New(), uuid.New()
		kept := api.Node{ID: uuid.New(), Name: "w-1201", NodePoolID: workerPool}
		recycled := api.Node{ID: uuid.New(), Name: "w-1202", NodePoolID: workerPool}
		recycledBy := api.Node{ID: uuid.New(), Name: "w-1203", NodePoolID: workerPool}
		stuckMonitoring := api.Node{ID: uuid.New(), Name: "m-0001", NodePoolID: monitoringPool, Conditions: api.NodeConditions{
			Provisioning: api.Condition{Status: api.ConditionStatusTrue, LastTransitionTime: created.Add(5 * time.Minute)},
		}}
		monitoring := api.Node{ID: uuid.New(), Name: "m-0002", NodePoolID: monitoringPool}
		backfill := api.Node{ID: uuid.New(), Name: "m-0003", NodePoolID: monitoringPool}
		r := nodeReplacements{start: created, early: []*earlyReplacement{{
			stuck: []api.Node{stuckMonitoring}, pool: "monitoring", desired: 2, raised: 3, removed: map[uuid.UUID]bool{stuckMonitoring.ID: true},
			before: map[uuid.UUID]bool{stuckMonitoring.ID: true, monitoring.ID: true}, removedAt: created.Add(36 * time.Minute), restored: true,
		}}}

		t.Log("Doing: listing the suite's removal of a monitoring node and the controller's removal of a worker, its replacement, then a monitoring backfill")
		r.record([]api.Node{controlPlane, kept, recycled, stuckMonitoring, monitoring}, created.Add(30*time.Minute))
		r.record([]api.Node{controlPlane, kept, monitoring}, created.Add(38*time.Minute))
		r.record([]api.Node{controlPlane, kept, recycledBy, monitoring}, created.Add(40*time.Minute))
		got, _ := r.report([]api.Node{controlPlane, kept, recycledBy, monitoring, backfill}, nil, created.Add(50*time.Minute), timeout)

		t.Log("Testing: only the worker pool's new node is the controller's replacement")
		require.Equal(t, "replaced nodes: 1, w-1202 (instance unknown, machine unknown); replacements: w-1203 (instance unknown, machine unknown); "+
			"replaced early by the suite: m-0001 (pool monitoring raised to 3, instance unknown, machine unknown, provisioning since 2026-12-14T10:05:00Z, "+
			`declared stuck at 2026-12-14T10:36:00Z, nodeAgentReady "", provisioning "") by none, no new node was claimed before the pool shrank back`, got)
	})

	t.Run("a worker the suite replaced early, new node first", func(t *testing.T) {
		pool := uuid.New()
		removedAt := created.Add(36 * time.Minute)
		early := api.Node{ID: uuid.New(), Name: "w-7200", NodePoolID: pool, Nico: &api.NicoNodeProvider{InstanceID: "7f3c2a10-5b9e-4d21-9c47-1e8a6f0b2d35"}, Conditions: api.NodeConditions{
			Provisioning: api.Condition{
				Status: api.ConditionStatusTrue, LastTransitionTime: created.Add(5 * time.Minute),
				Message: "preflight attempt 31 failed: dial tcp 10.0.4.17:8443: i/o timeout",
			},
			NodeAgentReady: api.Condition{Status: api.ConditionStatusFalse, Message: "dial tcp 10.0.4.17:8443: i/o timeout"},
		}}
		peer := api.Node{ID: uuid.New(), Name: "w-7199", NodePoolID: pool, Conditions: api.NodeConditions{
			ProvisioningClaimed: api.Condition{Status: api.ConditionStatusTrue},
		}}
		otherPool := api.Node{ID: uuid.New(), Name: "m-0001", NodePoolID: uuid.New(), Conditions: api.NodeConditions{
			ProvisioningClaimed: api.Condition{Status: api.ConditionStatusTrue},
		}}
		deleting := early
		deleting.Conditions.Deleting.Status = api.ConditionStatusTrue
		pending := api.Node{ID: uuid.New(), Name: "w-7300", NodePoolID: pool}
		claimed := pending
		claimed.Conditions.ProvisioningClaimed.Status = api.ConditionStatusTrue
		ready := claimed
		ready.Conditions.KubernetesReady = api.Condition{Status: api.ConditionStatusTrue, LastTransitionTime: created.Add(58 * time.Minute)}

		t.Log("Doing: listing the pool a minute after the suite raised it by one and removed the stuck worker")
		e := &earlyReplacement{
			stuck: []api.Node{early}, pool: "workers", desired: 50, removed: map[uuid.UUID]bool{early.ID: true},
			before: map[uuid.UUID]bool{early.ID: true, peer.ID: true}, removedAt: removedAt, raised: 51,
		}
		settled := e.settle([]api.Node{controlPlane, peer, otherPool, deleting, pending}, removedAt.Add(time.Minute))

		t.Log("Testing: an old node of the pool, a node of another pool or a new node not yet claimed is not the replacement")
		require.False(t, settled)

		t.Log("Doing: listing once the new node is claimed")
		settled = e.settle([]api.Node{controlPlane, peer, otherPool, deleting, claimed}, removedAt.Add(2*time.Minute))

		t.Log("Testing: the pool may go back to its desired count, and the new node is recorded")
		require.True(t, settled)
		require.Equal(t, []uuid.UUID{claimed.ID}, nodeIDs(e.replacements))

		t.Log("Doing: listing the pool of a batch of two removed workers with no new node for 9, then 10 minutes")
		second, third := early, early
		second.ID, second.Name, second.Nico = uuid.New(), "w-7201", nil
		third.ID, third.Name, third.Nico = uuid.New(), "w-7203", nil
		fallback := &earlyReplacement{
			stuck: []api.Node{second, third}, pool: "workers", desired: 50, removed: map[uuid.UUID]bool{second.ID: true, third.ID: true},
			before: map[uuid.UUID]bool{second.ID: true, third.ID: true}, removedAt: removedAt, raised: 52,
		}
		require.False(t, fallback.settle([]api.Node{controlPlane}, removedAt.Add(9*time.Minute)))
		settled = fallback.settle([]api.Node{controlPlane}, removedAt.Add(earlyReplacementWait))

		t.Log("Testing: after the wait the pool goes back to its desired count with no replacement")
		require.True(t, settled)
		require.Empty(t, fallback.replacements)

		t.Log("Doing: reporting a tenant with both early replacements and a third whose delete failed, the first one's machine listed only before its removal and its new node Ready")
		e.restored, fallback.restored = true, true
		failed := &earlyReplacement{stuck: []api.Node{{ID: uuid.New(), Name: "w-7202", NodePoolID: pool}}, pool: "workers", desired: 50, restored: true}
		withMachine := early
		withMachine.Nico = &api.NicoNodeProvider{InstanceID: early.Nico.InstanceID, MachineID: machineID}
		r := nodeReplacements{start: created, early: []*earlyReplacement{e, fallback, failed}}
		r.record([]api.Node{controlPlane, peer, withMachine}, created.Add(30*time.Minute))
		got, _ := r.report([]api.Node{controlPlane, peer, deleting, ready}, nil, created.Add(59*time.Minute), timeout)

		t.Log("Testing: the entry names each worker removed early once, with its machine, pool, times, last messages and new nodes, and leaves out the one never removed")
		require.Equal(t, "replaced nodes: 0; "+
			"replaced early by the suite: w-7200 (pool workers raised to 51, instance 7f3c2a10-5b9e-4d21-9c47-1e8a6f0b2d35, machine "+machineID+", "+
			"provisioning since 2026-12-14T10:05:00Z, declared stuck at 2026-12-14T10:36:00Z, "+
			`nodeAgentReady "dial tcp 10.0.4.17:8443: i/o timeout", provisioning "preflight attempt 31 failed: dial tcp 10.0.4.17:8443: i/o timeout") `+
			"by w-7300 (Ready at 2026-12-14T10:58:00Z), "+
			"w-7201 (pool workers raised to 52, instance unknown, machine unknown, provisioning since 2026-12-14T10:05:00Z, declared stuck at 2026-12-14T10:36:00Z, "+
			`nodeAgentReady "dial tcp 10.0.4.17:8443: i/o timeout", provisioning "preflight attempt 31 failed: dial tcp 10.0.4.17:8443: i/o timeout"), `+
			"w-7203 (pool workers raised to 52, instance unknown, machine unknown, provisioning since 2026-12-14T10:05:00Z, declared stuck at 2026-12-14T10:36:00Z, "+
			`nodeAgentReady "dial tcp 10.0.4.17:8443: i/o timeout", provisioning "preflight attempt 31 failed: dial tcp 10.0.4.17:8443: i/o timeout") `+
			"by none, no new node was claimed before the pool shrank back", got)

		t.Log("Doing: reporting the same tenant once the worker removed early is gone and its new node is listed")
		gone := nodeReplacements{start: created, early: r.early}
		gone.record([]api.Node{controlPlane, peer, withMachine}, created.Add(30*time.Minute))
		goneGot, _ := gone.report([]api.Node{controlPlane, peer, ready}, nil, created.Add(59*time.Minute), timeout)

		t.Log("Testing: neither the worker nor its new node shows up again as a controller replacement")
		require.Equal(t, got, goneGot)
	})
}

func TestNextEarlyAction(t *testing.T) {
	const after = 30 * time.Minute
	now := time.Date(2026, 12, 15, 15, 47, 0, 0, time.UTC)
	latestStart := now.Add(time.Hour)
	poolID, monitoringID := uuid.New(), uuid.New()
	pools := []api.NodePool{{ID: poolID, Name: "workers", DesiredNodeCount: 50}, {ID: monitoringID, Name: "monitoring", DesiredNodeCount: 2}}
	desired := map[string]int{"workers": 50, "monitoring": 2}
	healthy := api.Node{ID: uuid.New(), Name: "w-7199", NodePoolID: poolID, Conditions: api.NodeConditions{
		Provisioned: api.Condition{Status: api.ConditionStatusTrue}, NodeAgentReady: api.Condition{Status: api.ConditionStatusTrue},
	}}
	stuckWorker := func(name string) api.Node {
		return api.Node{ID: uuid.New(), Name: name, NodePoolID: poolID, Conditions: api.NodeConditions{
			Provisioning:   api.Condition{Status: api.ConditionStatusTrue, LastTransitionTime: now.Add(-45 * time.Minute)},
			NodeAgentReady: api.Condition{Status: api.ConditionStatusFalse, Message: "dial tcp 10.0.4.17:8443: i/o timeout"},
		}}
	}
	stuck := stuckWorker("w-7200")
	stuckMonitoring := stuckWorker("m-0001")
	stuckMonitoring.NodePoolID = monitoringID
	five := []api.Node{stuck, stuckWorker("w-7201"), stuckWorker("w-7202"), stuckWorker("w-7203"), stuckWorker("w-7204")}
	olderDeleting := api.Node{ID: uuid.New(), Name: "w-7100", NodePoolID: poolID, Conditions: api.NodeConditions{
		Deleting: api.Condition{Status: api.ConditionStatusTrue},
	}}
	deleteRequested := olderDeleting
	deleteRequested.Conditions = api.NodeConditions{DeleteRequested: api.Condition{Status: api.ConditionStatusTrue}}
	claimedNode := func(name string) api.Node {
		return api.Node{ID: uuid.New(), Name: name, NodePoolID: poolID, Conditions: api.NodeConditions{
			ProvisioningClaimed: api.Condition{Status: api.ConditionStatusTrue},
		}}
	}
	claimed, claimed2, claimed3 := claimedNode("w-7300"), claimedNode("w-7301"), claimedNode("w-7302")
	inFlight := func() nodeReplacements {
		return nodeReplacements{early: []*earlyReplacement{{
			stuck: []api.Node{olderDeleting}, removedAt: now.Add(-time.Minute), pool: "workers", desired: 50, raised: 51,
			removed: map[uuid.UUID]bool{olderDeleting.ID: true}, before: map[uuid.UUID]bool{olderDeleting.ID: true, healthy.ID: true, stuck.ID: true},
		}}}
	}
	batchInFlight := func(removedAt time.Time, removedWorkers ...api.Node) nodeReplacements {
		if removedWorkers == nil {
			removedWorkers = five[1:4]
		}
		removed := map[uuid.UUID]bool{}
		for _, w := range removedWorkers {
			removed[w.ID] = true
		}
		return nodeReplacements{early: []*earlyReplacement{{
			stuck: five[1:4], removedAt: removedAt, pool: "workers", desired: 50, raised: 53, removed: removed,
			before: map[uuid.UUID]bool{healthy.ID: true, five[0].ID: true, five[1].ID: true, five[2].ID: true, five[3].ID: true},
		}}}
	}
	removedBefore := func() nodeReplacements {
		r := inFlight()
		r.early[0].restored = true
		return r
	}
	attempted := func() nodeReplacements {
		return nodeReplacements{early: []*earlyReplacement{{stuck: []api.Node{stuck}, pool: "workers", desired: 50, restored: true}}}
	}

	cases := []struct {
		name         string
		r            nodeReplacements
		nodes        []api.Node
		latestStart  time.Time
		wantReplace  []uuid.UUID
		wantRestore  bool
		wantDeferred []uuid.UUID
		wantPool     string
	}{
		{name: "a stuck worker raises its pool to the spec's count plus one", nodes: []api.Node{healthy, stuck}, latestStart: latestStart, wantReplace: nodeIDs([]api.Node{stuck})},
		{name: "three stuck workers in one listing make one batch", nodes: append([]api.Node{healthy}, five[:3]...), latestStart: latestStart, wantReplace: nodeIDs(five[:3])},
		{
			name: "five stuck workers make a batch of three and leave two to the controller", nodes: append([]api.Node{healthy}, five...), latestStart: latestStart,
			wantReplace: nodeIDs(five[:3]), wantDeferred: nodeIDs(five[3:]),
		},
		{name: "no batch while a row of the pool is deleting", nodes: []api.Node{healthy, olderDeleting, stuck}, latestStart: latestStart},
		{
			name: "a pool with a row deleting leaves the batch to a stuck worker of another pool", nodes: []api.Node{healthy, olderDeleting, stuck, stuckMonitoring},
			latestStart: latestStart, wantReplace: nodeIDs([]api.Node{stuckMonitoring}), wantPool: "monitoring",
		},
		{name: "no batch while a worker removed early is still listed", r: removedBefore(), nodes: []api.Node{healthy, deleteRequested, stuck}, latestStart: latestStart},
		{name: "a batch once the worker removed early is gone", r: removedBefore(), nodes: []api.Node{healthy, stuck}, latestStart: latestStart, wantReplace: nodeIDs([]api.Node{stuck})},
		{name: "no new batch near the deadline", nodes: []api.Node{healthy, stuck}, latestStart: now.Add(-time.Second)},
		{name: "no second batch while one is in flight, and the worker waits", r: inFlight(), nodes: []api.Node{healthy, stuck}, latestStart: latestStart},
		{name: "the one in flight shrinks back once its new node is claimed", r: inFlight(), nodes: []api.Node{healthy, olderDeleting, stuck, claimed}, latestStart: latestStart, wantRestore: true},
		{
			name: "a batch of three stays raised with one of three new nodes claimed", r: batchInFlight(now.Add(-time.Minute)),
			nodes: []api.Node{healthy, five[0], claimed}, latestStart: latestStart,
		},
		{
			name: "a batch of three shrinks back once three new nodes are claimed", r: batchInFlight(now.Add(-time.Minute)),
			nodes: []api.Node{healthy, five[0], claimed, claimed2, claimed3}, latestStart: latestStart, wantRestore: true,
		},
		{
			name: "a batch of three with one recovered stays raised with one new node claimed", r: batchInFlight(now.Add(-time.Minute), five[1], five[2]),
			nodes: []api.Node{healthy, five[0], five[3], claimed}, latestStart: latestStart,
		},
		{
			name: "a batch of three with one recovered shrinks back once two new nodes are claimed", r: batchInFlight(now.Add(-time.Minute), five[1], five[2]),
			nodes: []api.Node{healthy, five[0], five[3], claimed, claimed2}, latestStart: latestStart, wantRestore: true,
		},
		{
			name: "a batch of three shrinks back after the wait with one new node claimed", r: batchInFlight(now.Add(-earlyReplacementWait)),
			nodes: []api.Node{healthy, five[0], claimed}, latestStart: latestStart, wantRestore: true,
		},
		{name: "no second attempt on a worker whose delete failed", r: attempted(), nodes: []api.Node{healthy, stuck}, latestStart: latestStart},
		{name: "no start on a worker left to the controller earlier", r: nodeReplacements{deferred: map[uuid.UUID]bool{stuck.ID: true}}, nodes: []api.Node{healthy, stuck}, latestStart: latestStart},
		{name: "a worker whose node agent answered once is not stuck", nodes: []api.Node{healthy, readyToJoin(stuck)}, latestStart: latestStart},
		{name: "nothing stuck", nodes: []api.Node{healthy}, latestStart: latestStart},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: deciding the step for a listing of", len(tc.nodes), "nodes")
			action, err := tc.r.nextEarlyAction(tc.nodes, pools, desired, now, tc.latestStart, after)
			require.NoError(t, err)

			t.Log("Testing: the step raises the pool for a batch, shrinks it back, leaves workers to the controller, or does nothing")
			require.Equal(t, tc.wantRestore, action.restore != nil)
			require.Equal(t, tc.wantDeferred, nodeIDs(action.deferred))
			require.Equal(t, tc.wantReplace != nil, action.replace != nil)
			if tc.wantReplace != nil {
				require.Equal(t, tc.wantReplace, nodeIDs(action.replace.stuck))
				require.Equal(t, cmp.Or(tc.wantPool, "workers"), action.replace.pool)
				require.Equal(t, desired[action.replace.pool], action.replace.desired)
			}
		})
	}

	t.Run("a worker that waited starts the next batch once the one in flight is restored", func(t *testing.T) {
		t.Log("Doing: deciding for a stuck worker while a batch is in flight, then again once that batch is restored and its row is gone")
		r := inFlight()
		action, err := r.nextEarlyAction([]api.Node{healthy, olderDeleting, stuck}, pools, desired, now, latestStart, after)
		require.NoError(t, err)
		require.Equal(t, earlyAction{}, action)
		r.early[0].restored = true
		action, err = r.nextEarlyAction([]api.Node{healthy, claimed, stuck}, pools, desired, now, latestStart, after)

		t.Log("Testing: the worker is not left to the controller, and the next listing starts its batch")
		require.NoError(t, err)
		require.Empty(t, r.deferred)
		require.NotNil(t, action.replace)
		require.Equal(t, nodeIDs([]api.Node{stuck}), nodeIDs(action.replace.stuck))
	})

	t.Run("a pool the spec does not ask for is an error", func(t *testing.T) {
		t.Log("Doing: deciding for a stuck worker whose pool the spec does not name")
		_, err := (&nodeReplacements{}).nextEarlyAction([]api.Node{stuck}, pools, map[string]int{}, now, latestStart, after)

		t.Log("Testing: the step is refused rather than guessed")
		require.ErrorContains(t, err, `node pool "workers", which the spec does not ask for`)
	})

	t.Run("a live desired count other than the spec's is an error", func(t *testing.T) {
		t.Log("Doing: deciding for a stuck worker whose pool someone else set to 52")
		raised := []api.NodePool{{ID: poolID, Name: "workers", DesiredNodeCount: 52}}
		_, err := (&nodeReplacements{}).nextEarlyAction([]api.Node{healthy, stuck}, raised, desired, now, latestStart, after)

		t.Log("Testing: the step is refused, so the suite never raises from a count it did not expect")
		require.ErrorContains(t, err, `node pool "workers" has desired count 52 and the spec asks for 50`)
	})
}

func TestReplaceStuckWorkerRestoresWithoutListingPools(t *testing.T) {
	removedAt := time.Date(2026, 12, 15, 15, 47, 0, 0, time.UTC)
	stuck := api.Node{ID: uuid.New(), Name: "w-7200", NodePoolID: uuid.New()}
	test := tenantTest{log: logr.Discard(), cluster: &api.Cluster{ID: uuid.New()}, replacements: nodeReplacements{early: []*earlyReplacement{{
		stuck: []api.Node{stuck}, pool: "workers", desired: 50, raised: 51, removedAt: removedAt,
		removed: map[uuid.UUID]bool{stuck.ID: true}, before: map[uuid.UUID]bool{stuck.ID: true},
	}}}}
	c := &fakeEarlyReplacementClient{listErr: errors.New("listing node pools: unexpected status 503 Service Unavailable")}

	t.Log("Doing: a listing after the wait of a batch in flight, while the node pool listing fails")
	err := test.replaceStuckWorker(t.Context(), c, nil, removedAt.Add(earlyReplacementWait), removedAt.Add(time.Hour))

	t.Log("Testing: the pool goes back to its desired count without listing the node pools")
	require.NoError(t, err)
	require.Equal(t, []string{"desired 50, ctx err <nil>, deadline false"}, c.calls)
	require.Nil(t, test.replacements.inFlight())
}

func TestApplyEarlyAction(t *testing.T) {
	declaredAt := time.Date(2026, 12, 15, 15, 47, 0, 0, time.UTC)
	poolID := uuid.New()
	stuckWorker := func(name string) api.Node {
		return api.Node{ID: uuid.New(), Name: name, NodePoolID: poolID, Conditions: api.NodeConditions{
			Provisioning:   api.Condition{Status: api.ConditionStatusTrue, LastTransitionTime: declaredAt.Add(-45 * time.Minute)},
			NodeAgentReady: api.Condition{Status: api.ConditionStatusFalse, Message: "dial tcp 10.0.4.17:8443: i/o timeout"},
		}}
	}
	stuck := stuckWorker("w-7200")
	three := []api.Node{stuck, stuckWorker("w-7201"), stuckWorker("w-7202")}
	replacement := func(workers ...api.Node) *earlyReplacement {
		return &earlyReplacement{stuck: workers, removedAt: declaredAt, pool: "workers", desired: 50, after: 30 * time.Minute}
	}
	raiseDeleteEach := []string{"desired 53, ctx err <nil>, deadline false", "get", "delete forceUnreachable true", "get", "delete forceUnreachable true", "get", "delete forceUnreachable true"}

	t.Run("raise to the spec's count plus one, then delete", func(t *testing.T) {
		t.Log("Doing: replacing a stuck worker that is still stuck when read again")
		c := &fakeEarlyReplacementClient{reread: stuck}
		var r nodeReplacements
		require.NoError(t, r.apply(t.Context(), c, logr.Discard(), earlyAction{replace: replacement(stuck)}))

		t.Log("Testing: the pool is raised to 51, the worker is read again before the forced delete, and it is in flight")
		require.Equal(t, []string{"desired 51, ctx err <nil>, deadline false", "get", "delete forceUnreachable true"}, c.calls)
		require.NotNil(t, r.inFlight())
		require.Equal(t, map[uuid.UUID]bool{stuck.ID: true}, r.removedEarly())
	})

	t.Run("a batch of three raises the pool to the spec's count plus three, then deletes each", func(t *testing.T) {
		t.Log("Doing: replacing three stuck workers found in one listing, each still stuck when read again")
		c := &fakeEarlyReplacementClient{reread: stuck}
		var r nodeReplacements
		require.NoError(t, r.apply(t.Context(), c, logr.Discard(), earlyAction{replace: replacement(three...)}))

		t.Log("Testing: one raise to 53, then a read and a forced delete per worker, and the batch is in flight with all three removed")
		require.Equal(t, raiseDeleteEach, c.calls)
		require.Equal(t, 53, r.inFlight().raised)
		require.Equal(t, map[uuid.UUID]bool{three[0].ID: true, three[1].ID: true, three[2].ID: true}, r.removedEarly())
	})

	t.Run("a worker of three recovered before removal sets the raise to the spec's count plus two", func(t *testing.T) {
		t.Log("Doing: replacing three stuck workers, the second of which has its node agent answer before its delete")
		recovered := three[1]
		recovered.Conditions.NodeAgentReady = api.Condition{Status: api.ConditionStatusTrue, LastTransitionTime: declaredAt.Add(time.Second)}
		c := &fakeEarlyReplacementClient{reread: stuck, rereads: map[uuid.UUID]api.Node{recovered.ID: recovered}}
		var r nodeReplacements
		log, lines := capturedLog()
		require.NoError(t, r.apply(t.Context(), c, log, earlyAction{replace: replacement(three...)}))

		t.Log("Testing: two deletes, the raise set to 52 on a bounded context, and only the two removed count as removed")
		require.Equal(t, []string{
			"desired 53, ctx err <nil>, deadline false", "get", "delete forceUnreachable true", "get", "get", "delete forceUnreachable true",
			"desired 52, ctx err <nil>, deadline true",
		}, c.calls)
		require.Equal(t, 52, r.inFlight().raised)
		require.Equal(t, map[uuid.UUID]bool{three[0].ID: true, three[2].ID: true}, r.removedEarly())

		t.Log("Testing: the log names the recovered worker and the lowered raise")
		require.Contains(t, *lines, `"level"=0 "msg"="worker recovered before removal" "node"="w-7201" "pool"="workers"`)
		require.Contains(t, *lines, `"level"=0 "msg"="lowered the raised pool to the workers removed" "pool"="workers" "desiredCount"=52`)
	})

	t.Run("a failed delete for one of three lowers the raise by one", func(t *testing.T) {
		t.Log("Doing: replacing three stuck workers, the API refusing the third one's delete")
		deleteErr := fmt.Errorf("deleting node %s: unexpected status 409 Conflict", three[2].ID)
		c := &fakeEarlyReplacementClient{reread: stuck, deleteErrs: map[uuid.UUID]error{three[2].ID: deleteErr}}
		var r nodeReplacements
		log, lines := capturedLog()
		err := r.apply(t.Context(), c, log, earlyAction{replace: replacement(three...)})

		t.Log("Testing: the error is returned, the raise goes from 53 to 52, and the two deleted stay in flight as removed")
		require.ErrorIs(t, err, deleteErr)
		require.Equal(t, append(slices.Clone(raiseDeleteEach), "desired 52, ctx err <nil>, deadline true"), c.calls)
		require.Equal(t, 52, r.inFlight().raised)
		require.Equal(t, map[uuid.UUID]bool{three[0].ID: true, three[1].ID: true}, r.removedEarly())
		require.Contains(t, *lines, `"level"=0 "msg"="early replacement failed" "operation"="delete" "node"="w-7202" "pool"="workers" "err"="`+deleteErr.Error()+`"`)
	})

	t.Run("a worker recovered before removal rolls the pool back without a delete", func(t *testing.T) {
		t.Log("Doing: replacing a stuck worker whose node agent answers between the listing and the delete")
		recovered := stuck
		recovered.Conditions.NodeAgentReady = api.Condition{Status: api.ConditionStatusTrue, LastTransitionTime: declaredAt.Add(time.Second)}
		c := &fakeEarlyReplacementClient{reread: recovered}
		var r nodeReplacements
		log, lines := capturedLog()
		require.NoError(t, r.apply(t.Context(), c, log, earlyAction{replace: replacement(stuck)}))

		t.Log("Testing: no delete is sent, the pool is set back to desired, the worker is not removed and is not tried again")
		require.Equal(t, []string{"desired 51, ctx err <nil>, deadline false", "get", "desired 50, ctx err <nil>, deadline true"}, c.calls)
		require.Nil(t, r.inFlight())
		require.Empty(t, r.removedEarly())
		action, err := r.nextEarlyAction([]api.Node{stuck}, []api.NodePool{{ID: stuck.NodePoolID, Name: "workers", DesiredNodeCount: 50}},
			map[string]int{"workers": 50}, declaredAt, declaredAt.Add(time.Hour), 30*time.Minute)
		require.NoError(t, err)
		require.Nil(t, action.replace)

		t.Log("Testing: the log names the recovered worker, its pool and the rollback")
		require.Equal(t, []string{
			`"level"=0 "msg"="worker recovered before removal" "node"="w-7200" "pool"="workers"`,
			`"level"=0 "msg"="lowered the raised pool to the workers removed" "pool"="workers" "desiredCount"=50`,
		}, (*lines)[1:])
	})

	t.Run("a failed raise rolls the pool back without a delete", func(t *testing.T) {
		t.Log("Doing: replacing a stuck worker whose pool raise the API refuses")
		raiseErr := errors.New("updating node pool: unexpected status 409 Conflict")
		c := &fakeEarlyReplacementClient{raiseErr: raiseErr}
		var r nodeReplacements
		log, lines := capturedLog()
		err := r.apply(t.Context(), c, log, earlyAction{replace: replacement(stuck)})

		t.Log("Testing: the error is returned, no delete is sent, the pool is set back to desired, and the log names the failed raise")
		require.ErrorIs(t, err, raiseErr)
		require.Equal(t, []string{"desired 51, ctx err <nil>, deadline false", "desired 50, ctx err <nil>, deadline true"}, c.calls)
		require.Nil(t, r.inFlight())
		require.Empty(t, r.removedEarly())
		require.Equal(t, []string{
			`"level"=0 "msg"="early replacement failed" "operation"="raise" "pool"="workers" "err"="` + raiseErr.Error() + `"`,
			`"level"=0 "msg"="lowered the raised pool to the workers removed" "pool"="workers" "desiredCount"=50`,
		}, (*lines)[1:])
	})

	t.Run("a failed delete rolls the pool back even on a canceled context", func(t *testing.T) {
		t.Log("Doing: replacing a stuck worker whose delete the API refuses, on a context canceled meanwhile")
		deleteErr := fmt.Errorf("deleting node %s: unexpected status 409 Conflict", stuck.ID)
		c := &fakeEarlyReplacementClient{deleteErr: deleteErr, reread: stuck}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var r nodeReplacements
		log, lines := capturedLog()
		err := r.apply(ctx, c, log, earlyAction{replace: replacement(stuck)})

		t.Log("Testing: the error is returned, the pool goes back to desired on a live bounded context, and no worker counts as removed")
		require.ErrorIs(t, err, deleteErr)
		require.Equal(t, []string{"desired 51, ctx err context canceled, deadline false", "get", "delete forceUnreachable true", "desired 50, ctx err <nil>, deadline true"}, c.calls)
		require.Nil(t, r.inFlight())
		require.Empty(t, r.removedEarly())

		t.Log("Testing: the log names the failed call, the worker, its pool, the error and the rollback")
		require.Equal(t, []string{
			`"level"=0 "msg"="early replacement failed" "operation"="delete" "node"="w-7200" "pool"="workers" "err"="` + deleteErr.Error() + `"`,
			`"level"=0 "msg"="lowered the raised pool to the workers removed" "pool"="workers" "desiredCount"=50`,
		}, (*lines)[1:])
	})

	t.Run("a failed delete whose rollback fails is restored on exit", func(t *testing.T) {
		t.Log("Doing: replacing a stuck worker whose delete and rollback both fail, then ending the readiness wait")
		deleteErr := fmt.Errorf("deleting node %s: unexpected status 503 Service Unavailable", stuck.ID)
		restoreErr := errors.New("updating node pool: unexpected status 503 Service Unavailable")
		c := &fakeEarlyReplacementClient{deleteErr: deleteErr, restoreErrs: []error{restoreErr}, reread: stuck}
		var r nodeReplacements
		log, lines := capturedLog()
		err := r.apply(t.Context(), c, log, earlyAction{replace: replacement(stuck)})
		require.ErrorIs(t, err, deleteErr)
		require.ErrorIs(t, err, restoreErr)
		require.Equal(t, `"level"=0 "msg"="could not lower the raised pool, so it stays raised until the batch shrinks back" "pool"="workers" "raisedTo"=51 "err"="`+
			restoreErr.Error()+`"`, (*lines)[len(*lines)-1])

		t.Log("Testing: the raised pool stays in flight without counting the worker as removed, and the exit sets it back")
		require.NotNil(t, r.inFlight())
		require.Empty(t, r.removedEarly())
		require.NoError(t, r.shrinkBackInFlight(t.Context(), c, logr.Discard()))
		require.Equal(t, "desired 50, ctx err <nil>, deadline true", c.calls[len(c.calls)-1])
		require.Nil(t, r.inFlight())
	})

	t.Run("deferred workers stay with the controller", func(t *testing.T) {
		t.Log("Doing: applying a step that leaves two stuck workers to the controller")
		c := &fakeEarlyReplacementClient{}
		var r nodeReplacements
		log, lines := capturedLog()
		require.NoError(t, r.apply(t.Context(), c, log, earlyAction{deferred: three[1:]}))

		t.Log("Testing: no API call is made, the workers are recorded so no later listing replaces them, and the log says so once")
		require.Empty(t, c.calls)
		require.Equal(t, map[uuid.UUID]bool{three[1].ID: true, three[2].ID: true}, r.deferred)
		require.Len(t, *lines, 1)
	})

	t.Run("the readiness wait's exit shrinks back the batch in flight", func(t *testing.T) {
		t.Log("Doing: ending the readiness wait with a batch of three in flight, then again")
		c := &fakeEarlyReplacementClient{}
		r := nodeReplacements{early: []*earlyReplacement{replacement(three...)}}
		require.NoError(t, r.shrinkBackInFlight(t.Context(), c, logr.Discard()))
		require.NoError(t, r.shrinkBackInFlight(t.Context(), c, logr.Discard()))

		t.Log("Testing: the pool goes back to desired once on a bounded context, and nothing is left in flight")
		require.Equal(t, []string{"desired 50, ctx err <nil>, deadline true"}, c.calls)
		require.Nil(t, r.inFlight())
	})
}

func TestReadinessWaitKeepsTheGraceWindowWhileAReplacementIsInFlight(t *testing.T) {
	t.Log("Doing: checking readiness with the 95% threshold met 10 minutes ago and a batch of two in flight")
	metAt := time.Now().Add(-10 * time.Minute)
	gate := newReadinessGraceGate(15*time.Minute, time.Time{})
	gate.thresholdMetAt = metAt
	two := []api.Node{{ID: uuid.New(), Name: "w-7200"}, {ID: uuid.New(), Name: "w-7201"}}
	test := tenantTest{replacements: nodeReplacements{early: []*earlyReplacement{
		{stuck: two, pool: "workers", desired: 50, raised: 52, removed: map[uuid.UUID]bool{two[0].ID: true, two[1].ID: true}},
	}}}
	err := test.assertDesiredNodesReadyWithGate(t.Context(), gate)

	t.Log("Testing: the check waits for the batch without restarting the grace window")
	require.ErrorContains(t, err, "early replacement of stuck workers w-7200, w-7201 in flight, node pool workers raised to 52")
	require.Equal(t, metAt, gate.thresholdMetAt)
}

// nodeIDs returns the IDs of nodes in order, or nil when there are none.
func nodeIDs(nodes []api.Node) []uuid.UUID {
	if len(nodes) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.ID)
	}
	return ids
}

// readyToJoin returns node with its ReadyToJoin condition True.
func readyToJoin(node api.Node) api.Node {
	node.Conditions.ReadyToJoin.Status = api.ConditionStatusTrue
	return node
}

// capturedLog returns a logger and the lines it writes, each line its key-value pairs.
func capturedLog() (logr.Logger, *[]string) {
	var lines []string
	return funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{}), &lines
}

func (f *fakeEarlyReplacementClient) ListNodePools(context.Context, uuid.UUID) ([]api.NodePool, error) {
	f.calls = append(f.calls, "list pools")
	return nil, f.listErr
}

func (f *fakeEarlyReplacementClient) UpdateNodePoolDesiredCount(ctx context.Context, _ uuid.UUID, desired int) (*api.NodePool, error) {
	_, deadline := ctx.Deadline()
	f.calls = append(f.calls, fmt.Sprintf("desired %d, ctx err %v, deadline %t", desired, ctx.Err(), deadline))
	if !deadline && f.raiseErr != nil {
		return nil, f.raiseErr
	}
	if deadline && len(f.restoreErrs) > 0 {
		err := f.restoreErrs[0]
		f.restoreErrs = f.restoreErrs[1:]
		return nil, err
	}
	return &api.NodePool{}, nil
}

func (f *fakeEarlyReplacementClient) GetNode(_ context.Context, id uuid.UUID) (*api.Node, error) {
	f.calls = append(f.calls, "get")
	if node, ok := f.rereads[id]; ok {
		return &node, nil
	}
	return &f.reread, nil
}

func (f *fakeEarlyReplacementClient) DeleteNode(_ context.Context, id uuid.UUID, opts ...nvke.DeleteNodeOption) error {
	req := api.DeleteNodeRequest{}
	for _, opt := range opts {
		opt(&req)
	}
	f.calls = append(f.calls, fmt.Sprintf("delete forceUnreachable %t", req.ForceUnreachable))
	return cmp.Or(f.deleteErrs[id], f.deleteErr)
}
