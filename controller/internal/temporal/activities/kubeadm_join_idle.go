// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/activity"
)

// KubeadmJoinIdleOutcome is how WaitForKubeadmJoinIdle stopped waiting.
type KubeadmJoinIdleOutcome string

const (
	// KubeadmJoinIdle means the agent canceled its kubeadm join, or reported none in flight.
	KubeadmJoinIdle KubeadmJoinIdleOutcome = "Idle"
	// KubeadmJoinAgentUnreachable means the agent didn't answer for UnreachableAfter.
	KubeadmJoinAgentUnreachable KubeadmJoinIdleOutcome = "AgentUnreachable"
	// KubeadmJoinStillPending means the agent still reported a join when Timeout ran out.
	KubeadmJoinStillPending KubeadmJoinIdleOutcome = "StillPending"
)

// WaitForKubeadmJoinIdleInput bounds WaitForKubeadmJoinIdle.
type WaitForKubeadmJoinIdleInput struct {
	NodeID uuid.UUID

	Timeout      time.Duration
	PollInterval time.Duration
	// UnreachableAfter is how long the agent may go without answering before
	// the wait ends. It also bounds each status call.
	UnreachableAfter time.Duration
}

// WaitForKubeadmJoinIdle makes sure the node's agent isn't running kubeadm
// join. It first asks the agent to cancel the join, which returns once kubeadm
// has exited. If that fails, for instance on an agent that predates
// CancelKubeadmJoin, it polls the agent until it isn't running a join, stops
// answering for UnreachableAfter, or Timeout runs out. None of these is an
// error; the outcome says which one happened. Overlapping joins on an agent
// without the RPC share a single status, so the wait can end before the last of them.
func (a *Activities) WaitForKubeadmJoinIdle(ctx context.Context, input WaitForKubeadmJoinIdleInput) (KubeadmJoinIdleOutcome, error) {
	heartbeatCancel := startActivityHeartbeat(ctx)
	defer heartbeatCancel()
	logger := activity.GetLogger(ctx)

	node, err := a.db.GetNode(ctx, input.NodeID)
	if err != nil {
		return "", fmt.Errorf("reading node: %w", err)
	}

	cancelStart := time.Now()
	cancelCtx, cancel := context.WithTimeout(ctx, min(input.UnreachableAfter, input.Timeout))
	canceled, err := a.nodeAgentClient.CancelKubeadmJoin(cancelCtx, node)
	cancel()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err == nil {
		logger.Info("No kubeadm join in flight", "nodeName", node.Name, "canceled", canceled)
		return KubeadmJoinIdle, nil
	}
	logger.Info("Could not cancel the kubeadm join; waiting for it instead", "nodeName", node.Name, "error", err)

	deadline := time.Now().Add(input.Timeout)
	ticker := time.NewTicker(input.PollInterval)
	defer ticker.Stop()

	// A failed cancel starts the unreachable window, so an agent that doesn't
	// answer still ends the wait after UnreachableAfter, not twice that.
	// An answer to the first poll, as from an agent without the RPC, clears it.
	lastErr := err.Error()
	failingSince := cancelStart
	var status, phase string
	for {
		callStart := time.Now()
		// A call may run only until the agent counts as unreachable or the wait
		// runs out, whichever comes first.
		callDeadline := callStart.Add(input.UnreachableAfter)
		if !failingSince.IsZero() {
			callDeadline = failingSince.Add(input.UnreachableAfter)
		}
		if deadline.Before(callDeadline) {
			callDeadline = deadline
		}
		callCtx, cancel := context.WithDeadline(ctx, callDeadline)
		resp, err := a.nodeAgentClient.GetKubeadmStatus(callCtx, node)
		cancel()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}

		if err != nil {
			lastErr = err.Error()
			if failingSince.IsZero() {
				failingSince = callStart
			}
			if time.Since(failingSince) >= input.UnreachableAfter {
				logger.Info("Agent unreachable; not waiting for a kubeadm join", "nodeName", node.Name, "error", lastErr)
				return KubeadmJoinAgentUnreachable, nil
			}
		} else {
			failingSince = time.Time{}
			status, phase = resp.GetKubeadmStatus(), resp.GetKubeadmPhase()
			if !strings.EqualFold(phase, kubeadmPhaseJoin) || !strings.EqualFold(status, kubeadmStatusPending) {
				logger.Info("No kubeadm join in flight", "nodeName", node.Name, "kubeadmStatus", status, "kubeadmPhase", phase)
				return KubeadmJoinIdle, nil
			}
		}

		if !time.Now().Before(deadline) {
			logger.Warn("Agent still reports a kubeadm join past kubeadm's own timeouts; treating it as stale",
				"nodeName", node.Name, "kubeadmStatus", status, "kubeadmPhase", phase, "lastError", lastErr)
			return KubeadmJoinStillPending, nil
		}

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}
