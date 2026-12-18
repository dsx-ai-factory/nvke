// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

type nodeAgentOperationSpec struct {
	ID   string
	Type string
	// ReplaceInterrupted allows a restart-safe operation to supersede
	// inactive, non-terminal records of its own type on a successful start.
	ReplaceInterrupted bool
}

type nodeAgentOperationProgress interface {
	SetStep(step string)
	SetResult(result string)
}

type nodeAgentOperationFunc func(context.Context, nodeAgentOperationProgress) error

type nodeAgentOperationProgressImpl struct {
	server      *NodeAgentServer
	operationID string
}

func (p nodeAgentOperationProgressImpl) SetStep(step string) {
	if err := p.server.setNodeAgentOperationStep(p.operationID, step); err != nil {
		slog.Error("failed to persist agent operation step",
			"operationID", p.operationID,
			"step", step,
			"err", err)
	}
}

func (p nodeAgentOperationProgressImpl) SetResult(result string) {
	if err := p.server.setNodeAgentOperationResult(p.operationID, result); err != nil {
		slog.Error("failed to persist agent operation result",
			"operationID", p.operationID,
			"result", result,
			"err", err)
	}
}

// startNodeAgentOperation and getNodeAgentOperation provide a small framework
// for node-local async operations.
//
// Semantics:
//   - Start requires a stable caller-provided operation ID and operation type.
//   - Starting the same active operation ID/type is idempotent and returns the
//     current persisted operation.
//   - Starting an already terminal operation ID/type returns the terminal state;
//     it does not run the operation again.
//   - An active worker blocks a different operation of the same type.
//   - A persisted non-terminal operation with no active in-process worker is
//     rejected unless the caller explicitly opts in to replacing it.
//
// Consumer pitfall: decide the restart contract before wiring a workflow. If the
// operation is safe to resume after agent restart, the operation function
// must be written to recover from persisted state before using this helper. If
// restart should be loud, call Start once and then poll GetStatus; stale
// non-terminal state will surface as FailedPrecondition instead of silently
// resuming or waiting forever.
func (n *NodeAgentServer) startNodeAgentOperation(
	spec nodeAgentOperationSpec,
	fn nodeAgentOperationFunc,
) (NodeAgentOperation, error) {
	spec.ID = strings.TrimSpace(spec.ID)
	spec.Type = strings.TrimSpace(spec.Type)
	if spec.ID == "" {
		return NodeAgentOperation{}, status.Error(codes.InvalidArgument, "operation_id is required")
	}
	if spec.Type == "" {
		return NodeAgentOperation{}, status.Error(codes.InvalidArgument, "operation type is required")
	}
	if fn == nil {
		return NodeAgentOperation{}, status.Error(codes.Internal, "operation function is nil")
	}

	n.operationStartMu.Lock()
	defer n.operationStartMu.Unlock()

	op, statusCopy, shouldStart, err := n.beginNodeAgentOperation(spec)
	if err != nil {
		return NodeAgentOperation{}, err
	}
	if statusCopy != nil {
		if err := n.persistNodeAgentOperationSnapshot(*statusCopy, op); err != nil {
			return NodeAgentOperation{}, status.Errorf(codes.Internal, "persist agent operation: %v", err)
		}
	}
	if shouldStart {
		var published bool
		op, published, err = n.publishNodeAgentOperationStart(spec)
		if err != nil {
			return NodeAgentOperation{}, err
		}
		if !published {
			return op, nil
		}
		go n.runNodeAgentOperation(spec.ID, fn)
	}
	return op, nil
}

func (n *NodeAgentServer) beginNodeAgentOperation(spec nodeAgentOperationSpec) (NodeAgentOperation, *NodeStatus, bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.ensureNodeAgentOperationStateLocked()

	op, interrupted, start, err := n.planNodeAgentOperationStartLocked(spec)
	if err != nil || !start {
		return op, nil, false, err
	}
	statusCopy := n.nodeStatusSnapshotLocked()
	for _, id := range interrupted {
		delete(statusCopy.NodeAgentOperations, id)
	}
	statusCopy.NodeAgentOperations[spec.ID] = op
	return op, &statusCopy, true, nil
}

func (n *NodeAgentServer) publishNodeAgentOperationStart(spec nodeAgentOperationSpec) (NodeAgentOperation, bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.ensureNodeAgentOperationStateLocked()
	op, interrupted, start, err := n.planNodeAgentOperationStartLocked(spec)
	if err != nil || !start {
		return op, false, err
	}
	if len(interrupted) > 0 {
		slog.Warn("replacing interrupted node agent operations", "type", spec.Type, "operationIDs", interrupted, "replacement", spec.ID)
	}
	for _, id := range interrupted {
		delete(n.NodeStatus.NodeAgentOperations, id)
	}
	n.NodeStatus.NodeAgentOperations[spec.ID] = op
	n.activeOperations[spec.ID] = struct{}{}
	return op, true, nil
}

// planNodeAgentOperationStartLocked checks the start without changing live
// state. Persist the replacement and removal of interrupted attempts in one
// snapshot so a failed write cannot lose the previous operation.
func (n *NodeAgentServer) planNodeAgentOperationStartLocked(spec nodeAgentOperationSpec) (NodeAgentOperation, []string, bool, error) {
	if existing, ok := n.NodeStatus.NodeAgentOperations[spec.ID]; ok {
		if existing.Type != spec.Type {
			return NodeAgentOperation{}, nil, false, status.Errorf(codes.FailedPrecondition,
				"operation %s already exists with type %s", spec.ID, existing.Type)
		}
		if _, active := n.activeOperations[spec.ID]; active || nodeAgentOperationTerminal(existing.Phase) {
			return existing, nil, false, nil
		}
		if !spec.ReplaceInterrupted {
			return NodeAgentOperation{}, nil, false, inactiveNodeAgentOperationError(existing)
		}
	}

	var interrupted []string
	for id, op := range n.NodeStatus.NodeAgentOperations {
		if op.Type != spec.Type || nodeAgentOperationTerminal(op.Phase) {
			continue
		}
		_, active := n.activeOperations[id]
		if active || (!spec.ReplaceInterrupted && op.Phase == NodeAgentOperationPhaseRunning) {
			return NodeAgentOperation{}, nil, false, status.Errorf(codes.FailedPrecondition,
				"operation %s of type %s is already %s", op.ID, op.Type, op.Phase)
		}
		if spec.ReplaceInterrupted {
			interrupted = append(interrupted, id)
		}
	}
	op := NodeAgentOperation{
		ID:    spec.ID,
		Type:  spec.Type,
		Phase: NodeAgentOperationPhaseRunning,
		Step:  "queued",
	}
	return op, interrupted, true, nil
}

func (n *NodeAgentServer) getNodeAgentOperation(spec nodeAgentOperationSpec) (NodeAgentOperation, error) {
	spec.ID = strings.TrimSpace(spec.ID)
	spec.Type = strings.TrimSpace(spec.Type)
	if spec.ID == "" {
		return NodeAgentOperation{}, status.Error(codes.InvalidArgument, "operation_id is required")
	}
	if spec.Type == "" {
		return NodeAgentOperation{}, status.Error(codes.InvalidArgument, "operation type is required")
	}

	n.mu.Lock()
	defer n.mu.Unlock()

	n.ensureNodeAgentOperationStateLocked()
	op, ok := n.NodeStatus.NodeAgentOperations[spec.ID]
	if !ok || op.Type != spec.Type {
		return NodeAgentOperation{}, status.Errorf(codes.NotFound, "operation %s of type %s not found", spec.ID, spec.Type)
	}
	_, active := n.activeOperations[spec.ID]
	if !nodeAgentOperationTerminal(op.Phase) && !active {
		return NodeAgentOperation{}, inactiveNodeAgentOperationError(op)
	}
	return op, nil
}

func (n *NodeAgentServer) runNodeAgentOperation(operationID string, fn nodeAgentOperationFunc) {
	progress := nodeAgentOperationProgressImpl{
		server:      n,
		operationID: operationID,
	}
	var err error
	defer func() {
		if r := recover(); r != nil {
			slog.Error("panic in agent operation",
				"operationID", operationID,
				"panic", r,
				"stack", string(debug.Stack()))
			err = fmt.Errorf("panic in %s: %v", operationID, r)
		}
		n.finishNodeAgentOperation(operationID, err)
	}()
	err = fn(context.Background(), progress)
}

func (n *NodeAgentServer) setNodeAgentOperationStep(operationID, step string) error {
	n.mu.Lock()
	n.ensureNodeAgentOperationStateLocked()
	op, ok := n.NodeStatus.NodeAgentOperations[operationID]
	if !ok {
		n.mu.Unlock()
		return fmt.Errorf("operation %s not found", operationID)
	}
	op.Step = strings.TrimSpace(step)
	n.NodeStatus.NodeAgentOperations[operationID] = op
	statusCopy := n.nodeStatusSnapshotLocked()
	n.mu.Unlock()

	return n.persistNodeAgentOperationSnapshot(statusCopy, op)
}

func (n *NodeAgentServer) setNodeAgentOperationResult(operationID, result string) error {
	n.mu.Lock()
	n.ensureNodeAgentOperationStateLocked()
	op, ok := n.NodeStatus.NodeAgentOperations[operationID]
	if !ok {
		n.mu.Unlock()
		return fmt.Errorf("operation %s not found", operationID)
	}
	op.Result = strings.TrimSpace(result)
	n.NodeStatus.NodeAgentOperations[operationID] = op
	statusCopy := n.nodeStatusSnapshotLocked()
	n.mu.Unlock()

	return n.persistNodeAgentOperationSnapshot(statusCopy, op)
}

func (n *NodeAgentServer) finishNodeAgentOperation(operationID string, operationErr error) {
	n.mu.Lock()
	n.ensureNodeAgentOperationStateLocked()

	op, ok := n.NodeStatus.NodeAgentOperations[operationID]
	if !ok {
		delete(n.activeOperations, operationID)
		n.mu.Unlock()
		return
	}
	if operationErr != nil {
		op.Phase = NodeAgentOperationPhaseFailed
		op.ErrorMessage = operationErr.Error()
		if strings.TrimSpace(op.Step) == "" || op.Step == "queued" {
			op.Step = "failed"
		}
	} else {
		op.Phase = NodeAgentOperationPhaseSucceeded
		op.Step = "succeeded"
		op.ErrorMessage = ""
	}
	n.NodeStatus.NodeAgentOperations[operationID] = op
	delete(n.activeOperations, operationID)
	statusCopy := n.nodeStatusSnapshotLocked()
	n.mu.Unlock()

	if err := n.persistNodeAgentOperationSnapshot(statusCopy, op); err != nil {
		slog.Error("failed to persist completed agent operation",
			"operationID", operationID,
			"phase", op.Phase,
			"err", err)
	}
}

func (n *NodeAgentServer) ensureNodeAgentOperationStateLocked() {
	if n.NodeStatus == nil {
		n.NodeStatus = &NodeStatus{}
	}
	if n.NodeStatus.NodeAgentOperations == nil {
		n.NodeStatus.NodeAgentOperations = map[string]NodeAgentOperation{}
	}
	if n.activeOperations == nil {
		n.activeOperations = map[string]struct{}{}
	}
}

func (n *NodeAgentServer) nodeStatusSnapshotLocked() NodeStatus {
	return cloneNodeStatus(n.NodeStatus)
}

func (n *NodeAgentServer) persistNodeAgentOperationSnapshot(statusCopy NodeStatus, op NodeAgentOperation) error {
	if n.Persister == nil {
		return nil
	}
	if err := n.Persister.Persist(&statusCopy); err != nil {
		return fmt.Errorf("persist operation %s (%s): %w", op.ID, op.Type, err)
	}
	return nil
}

func nodeAgentOperationTerminal(phase NodeAgentOperationPhase) bool {
	return phase == NodeAgentOperationPhaseSucceeded || phase == NodeAgentOperationPhaseFailed
}

func inactiveNodeAgentOperationError(op NodeAgentOperation) error {
	return status.Errorf(codes.FailedPrecondition,
		"operation %s (%s) is non-terminal in persisted state, but no worker is active; agent may have restarted during the operation",
		op.ID, op.Type)
}

func nodeAgentOperationToProto(op NodeAgentOperation) *pb.NodeAgentOperationStatus {
	return &pb.NodeAgentOperationStatus{
		OperationId:  op.ID,
		Phase:        nodeAgentOperationPhaseToProto(op.Phase),
		Step:         op.Step,
		ErrorMessage: op.ErrorMessage,
	}
}

func nodeAgentOperationPhaseToProto(phase NodeAgentOperationPhase) pb.NodeAgentOperationPhase {
	switch phase {
	case NodeAgentOperationPhaseRunning:
		return pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_RUNNING
	case NodeAgentOperationPhaseSucceeded:
		return pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_SUCCEEDED
	case NodeAgentOperationPhaseFailed:
		return pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_FAILED
	default:
		return pb.NodeAgentOperationPhase_NODE_AGENT_OPERATION_PHASE_UNSPECIFIED
	}
}
