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
