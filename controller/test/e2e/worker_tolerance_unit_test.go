// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"flag"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/dsx-ai-factory/nvke/controller/api"
)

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

func TestEffectiveKapsBenchWorkers(t *testing.T) {
	require.Equal(t, 48, effectiveKapsBenchWorkers(50, 48))
	require.Equal(t, 50, effectiveKapsBenchWorkers(50, 0))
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
		readyCount, unready, err := evaluateControllerNodeReadiness(pools, makeNodes(48, 2), expected, 95)
		require.NoError(t, err)
		require.Equal(t, 48, readyCount)
		require.Len(t, unready, 2)
		require.Equal(t, "w-48", unready[0].Name)
		require.Equal(t, "w-49", unready[1].Name)
	})

	t.Run("rejects 47/50 workers at 95%", func(t *testing.T) {
		_, _, err := evaluateControllerNodeReadiness(pools, makeNodes(47, 2), expected, 95)
		require.ErrorContains(t, err, "47/50 ready nodes; need at least 48")
	})

	t.Run("rejects unready monitoring node even when workers meet threshold", func(t *testing.T) {
		_, _, err := evaluateControllerNodeReadiness(pools, makeNodes(50, 1), expected, 95)
		require.ErrorContains(t, err, `node pool "monitoring" has 1/2 ready nodes; need at least 2`)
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
		ids, skipped, err := tpmAgentIDsWithToleratedWorkers("example.org", machines, 4, map[string]bool{"w-1": true, "w-2": true})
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
		_, _, err := tpmAgentIDsWithToleratedWorkers("example.org", machines, 3, map[string]bool{"w-1": true})
		require.ErrorContains(t, err, "Machine m-0")
	})

	t.Run("rejects unattested control-plane machine even if named", func(t *testing.T) {
		machines := []unstructured.Unstructured{
			machine("cp-0", "", true),
			machine("w-0", "/spire/agent/tpm/w0", false),
		}
		_, _, err := tpmAgentIDsWithToleratedWorkers("example.org", machines, 2, map[string]bool{"cp-0": true})
		require.ErrorContains(t, err, "Machine cp-0")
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

		t.Log("Testing: the entry counts it as being replaced, not a bare 0, and keeps the machine the later listings lacked")
		require.True(t, ok)
		require.Equal(t, "replaced nodes: 1, w-3800 (instance 7f3c2a10-5b9e-4d21-9c47-1e8a6f0b2d35, machine "+machineID+", being replaced); replacements: none", got)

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
}
