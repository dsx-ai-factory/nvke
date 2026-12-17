// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvke

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api"
)

func TestIsWorkerStuckProvisioning(t *testing.T) {
	const after = 30 * time.Minute
	now := time.Date(2026, 12, 15, 15, 47, 0, 0, time.UTC)
	provisioning := func(since time.Duration) api.Node {
		return api.Node{Name: "w-7200", Conditions: api.NodeConditions{
			Provisioning:   api.Condition{Status: api.ConditionStatusTrue, LastTransitionTime: now.Add(-since)},
			NodeAgentReady: api.Condition{Status: api.ConditionStatusFalse, Message: "dial tcp 10.0.4.17:8443: i/o timeout"},
		}}
	}
	agentReady := provisioning(45 * time.Minute)
	agentReady.Conditions.NodeAgentReady.Status = api.ConditionStatusTrue
	provisioned := provisioning(45 * time.Minute)
	provisioned.Conditions.Provisioned.Status = api.ConditionStatusTrue
	readyToJoin := provisioning(45 * time.Minute)
	readyToJoin.Conditions.ReadyToJoin.Status = api.ConditionStatusTrue
	deleting := provisioning(45 * time.Minute)
	deleting.Conditions.Deleting.Status = api.ConditionStatusTrue
	controlPlane := provisioning(45 * time.Minute)
	controlPlane.ControlPlane = true
	neverStamped := provisioning(0)
	neverStamped.Conditions.Provisioning.LastTransitionTime = time.Time{}
	agentDownSinceCreate := provisioning(45 * time.Minute)
	agentDownSinceCreate.Conditions.NodeAgentReady.LastTransitionTime = now.Add(-47 * time.Minute)
	agentAnsweredThenFailed := provisioning(45 * time.Minute)
	agentAnsweredThenFailed.Conditions.NodeAgentReady.LastTransitionTime = now.Add(-20 * time.Minute)

	cases := []struct {
		name string
		node api.Node
		want bool
	}{
		{name: "fresh worker", node: provisioning(10 * time.Minute), want: false},
		{name: "exactly at the cutoff", node: provisioning(after), want: false},
		{name: "worker provisioning past the cutoff, zero node agent lastTransitionTime", node: provisioning(45 * time.Minute), want: true},
		{name: "node agent answered", node: agentReady, want: false},
		{name: "node agent False since before provisioning began", node: agentDownSinceCreate, want: true},
		{name: "node agent answered after provisioning began, then failed", node: agentAnsweredThenFailed, want: false},
		{name: "node agent answered once and preflight passed", node: readyToJoin, want: false},
		{name: "provisioned", node: provisioned, want: false},
		{name: "already deleting", node: deleting, want: false},
		{name: "control plane", node: controlPlane, want: false},
		{name: "zero lastTransitionTime", node: neverStamped, want: false},
		{name: "not provisioning", node: api.Node{Name: "w-7201"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: checking a node whose Provisioning condition is", tc.node.Conditions.Provisioning.Status)
			got := IsWorkerStuckProvisioning(tc.node, now, after)

			t.Log("Testing: only a worker past the cutoff whose agent never answered, not provisioned and not deleting is stuck")
			require.Equal(t, tc.want, got)
		})
	}
}
