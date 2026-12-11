// SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
	"github.com/dsx-ai-factory/nvke/controller/internal/metrics"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/activities"
)

type HookType string

const (
	BeforeRemoveNode HookType = "before-remove"
	AfterRemoveNode  HookType = "after-remove"
)

type TeardownNodeInput = nodes.TeardownNodeInput

type MachineHealthIssue = nodes.MachineHealthIssue

const (
	drainNodeActivityTimeout = 3 * time.Minute

	// forceDrainMaxAttempts is the maximum number of attempts of a drain that can
	// force-delete pods.
	forceDrainMaxAttempts = 3

	// forceUnreachableHookMaxAttempts bounds teardown-hook retries when the node
	// is being force-deleted as unreachable, so a hook that can never succeed
	// against a dead node fails fast instead of retrying forever.
	forceUnreachableHookMaxAttempts = 3

	// forceUnreachableRunbookEnvKey is exported to teardown hook runbooks when
	// the operator has declared the node unreachable.
	forceUnreachableRunbookEnvKey = "FORCE_UNREACHABLE"
)

// NewMachineHealthIssueFromJSON creates a MachineHealthIssue from JSON data,
// normalizing it to ensure required fields have sensible defaults.
// Use this when reading MachineHealthIssue from external/untrusted sources (e.g., annotations).
// Empty or whitespace-only input yields nil, nil.
func NewMachineHealthIssueFromJSON(data []byte) (*MachineHealthIssue, error) {
	return nodes.NewMachineHealthIssueFromJSON(data)
}

func TeardownNode(ctx workflow.Context, input TeardownNodeInput) error {
	logger := workflow.GetLogger(ctx)

	workflowStart := workflow.Now(ctx)

	labels, labelsErr := getNodeMetricLabels(ctx, input.NodeID)
	if labelsErr != nil {
		logger.Warn("failed to get node metric labels, metrics will use unknown", "error", labelsErr)
		labels = nodeMetricLabels{ClusterName: unknownValue, NodeType: unknownValue}
	}

	// Check if node is a CP node
	isCPNode, err := isControlPlaneNode(ctx, input.NodeID)
	if err != nil {
		return fmt.Errorf("failed to check if node is a control-plane node: %w", err)
	}

	// if CP node, remove terminate label and finish workflow with success
	if isCPNode && !input.AllowCPNode {
		logger.Warn("Skipping teardown: Node is a control-plane node. label based teardown is not allowed for control-plane nodes", "nodeID", input.NodeID)
		// Clear the request in both domains: it may have been applied by hand
		// under either one.
		labelArgs := append(keys.Terminate.RemoveSelectors(), keys.TerminateStatus.Selector(constants.LabelValueTerminateStatusNotAllowed))
		tryApplyNodeTerminatingLabels(ctx, input, labelArgs...)
		return nil
	}

	terminateStatus := keys.TerminateStatus.Selector(constants.LabelValueTerminateStatusInProgress)
	tryApplyNodeTerminatingLabels(ctx, input, terminateStatus)

	if err := teardownNode(ctx, input, labels); err != nil {
		// Best effort to update the node conditions to indicate the teardown workflow failed
		if err := updateNodeDeletingMessage(ctx, input.NodeID, fmt.Sprintf("Workflow failed: %s", err)); err != nil {
			logger.Error("failed to update node conditions", "error", err)
		}

		if !workflow.IsReplaying(ctx) {
			metrics.RecordTeardownFailed(labels.ClusterName, labels.NodeType, workflow.Now(ctx).Sub(workflowStart))
		}
		return fmt.Errorf("failed to teardown node: %w", err)
	}

	totalDuration := workflow.Now(ctx).Sub(workflowStart)
	if !workflow.IsReplaying(ctx) {
		metrics.RecordTeardownCompleted(labels.ClusterName, labels.NodeType, totalDuration)
	}

	logger.Info("Node teardown complete",
		"nodeID", input.NodeID,
		"duration", totalDuration.Seconds(),
		"clusterName", labels.ClusterName,
		"nodeType", labels.NodeType,
	)

	return nil
}

func teardownNode(ctx workflow.Context, input TeardownNodeInput, labels nodeMetricLabels) error {
	var a *activities.Activities

	logger := workflow.GetLogger(ctx)
	logger.Info("Tearing down node", "nodeID", input.NodeID, "reason", input.Reason, "machineHealthIssue", input.MachineHealthIssue)

	if input.NodeID == uuid.Nil {
		return errors.New("nodeID is required")
	}

	recordPhase := func(phase string, start, end time.Time) {
		if !workflow.IsReplaying(ctx) {
			metrics.RecordTeardownPhase(labels.ClusterName, labels.NodeType, phase, end.Sub(start))
		}
	}

	if err := cancelNodeProvisionWorkflow(ctx, input.NodeID); err != nil {
		return fmt.Errorf("failed to cancel node provision workflow: %w", err)
	}

	if err := cancelNodeJoinWorkflow(ctx, input.NodeID); err != nil {
		return fmt.Errorf("failed to cancel node join workflow: %w", err)
	}

	if err := cancelNodeRebootWorkflow(ctx, input.NodeID); err != nil {
		return fmt.Errorf("failed to cancel node reboot workflow: %w", err)
	}

	infraDeleteStart := workflow.Now(ctx)
	err := teardownCAPIMachine(ctx, input.NodeID, input.MachineHealthIssue, input.ForceUnreachable)
	recordPhase("capi_delete", infraDeleteStart, workflow.Now(ctx))
	if err != nil {
		return err
	}
	if err := waitForCAPIMachinePreTerminate(ctx, input.NodeID); err != nil {
		return err
	}

	clusterRemoveStart := workflow.Now(ctx)
	needsKubeCleanup, err := prepareNodeForInfrastructureDeletion(ctx, input)
	recordPhase("cluster_remove", clusterRemoveStart, workflow.Now(ctx))
	if err != nil {
		return fmt.Errorf("failed to run cluster cleanup phase: %w", err)
	}

	if err := releaseCAPIMachinePreTerminateHook(ctx, input.NodeID); err != nil {
		return err
	}

	if err := waitForCAPIMachineDeletion(ctx, input.NodeID); err != nil {
		return err
	}

	if needsKubeCleanup {
		if err := deleteKubeNode(ctx, input); err != nil {
			return fmt.Errorf("failed to complete cluster cleanup phase: failed to delete kube node: %w", err)
		}
		if err := runTeardownHooks(ctx, input, AfterRemoveNode); err != nil {
			return fmt.Errorf("failed to complete cluster cleanup phase: failed to run afterRemoveNode hooks: %w", err)
		}
	}

	if err := workflow.ExecuteActivity(withDBOptions(ctx), a.DeleteNode, input.NodeID).Get(ctx, nil); err != nil {
		return fmt.Errorf("failed to delete node: %w", err)
	}

	return nil
}

// prepareNodeForInfrastructureDeletion runs the steps that require the target
// machine to still exist. Its result reports whether Kubernetes cleanup must run
// after the provider deletes the machine.
func prepareNodeForInfrastructureDeletion(
	ctx workflow.Context,
	input TeardownNodeInput,
) (bool, error) {
	if input.SkipRemoveFromCluster {
		return false, resetNodeForClusterTeardown(ctx, input)
	}

	logger := workflow.GetLogger(ctx)

	var a *activities.Activities

	// The input flag is baked into the workflow start event and can be stale. Read
	// ahead of the remove-node hooks, which need a live control plane like drain does.
	var cluster db.Cluster
	if err := workflow.ExecuteActivity(withDBOptions(ctx), a.GetClusterForNode, input.NodeID).Get(ctx, &cluster); err != nil {
		return false, fmt.Errorf("failed to get cluster: %w", err)
	}
	if cluster.Conditions.Deleting.Status == db.ConditionStatusTrue {
		logger.Info("Cluster is deleting; skipping live removal for node teardown",
			"nodeID", input.NodeID, "clusterID", cluster.ID)
		return false, resetNodeForClusterTeardown(ctx, input)
	}

	if err := runTeardownHooks(ctx, input, BeforeRemoveNode); err != nil {
		return false, fmt.Errorf("failed to run beforeRemoveNode hooks: %w", err)
	}

	var node db.Node
	if err := workflow.ExecuteActivity(withDBOptions(ctx), a.GetNode, input.NodeID).Get(ctx, &node); err != nil {
		return false, fmt.Errorf("failed to get node: %w", err)
	}

	var nodePool db.NodePool
	if err := workflow.ExecuteActivity(withDBOptions(ctx), a.GetNodePoolForNode, input.NodeID).Get(ctx, &nodePool); err != nil {
		return false, fmt.Errorf("failed to get node pool: %w", err)
	}
	isControlPlane := nodePool.ControlPlane

	// Live-cluster removal requires a surviving joined control-plane node: direct
	// tenant API drain/delete calls need a reachable API server, and the etcd RPC
	// must run on a member other than the target. When no such peer exists — e.g.
	// tearing down the last joined CP, or a never-provisioned cluster — skip the
	// live-cluster steps and fall through to local kubeadm reset.
	hasSurvivingJoinedCP, err := hasJoinedControlPlaneNodeExcluding(ctx, cluster.ID, input.NodeID)
	if err != nil {
		return false, err
	}
	if !hasSurvivingJoinedCP {
		logger.Info("Skipping Kubernetes node removal: no surviving joined control plane nodes available",
			"nodeID", input.NodeID, "clusterID", cluster.ID)
		attemptKubeadmReset(ctx, input.NodeID, isControlPlane)
		return false, nil
	}

	if err := drainNode(ctx, input, node, isControlPlane); err != nil {
		return false, fmt.Errorf("failed to drain node: %w", err)
	}

	if isControlPlane {
		// Graceful shutdown stops the kube-apiserver and etcd on the target before
		// its etcd member is removed, so a node that is actually serving quorum
		// leaves cleanly. A control-plane node that never joined has no running
		// kube-apiserver or etcd to stop and -- when it also never provisioned, as a
		// rebalance surge that could not resolve a release -- no reachable agent to
		// receive the RPC. Attempting it there dials an agent that never existed and
		// retries to the activity's schedule-to-close, failing the teardown, which
		// the control-plane controller then restarts in a loop. Skip it; the etcd
		// member removal below still runs against a surviving member and is a no-op
		// when the member is absent.
		if node.Conditions.Joined.Status == db.ConditionStatusTrue {
			logger.Info("Start and wait for control-plane graceful shutdown", "nodeID", input.NodeID, "nodeName", node.Name)
			if err := waitForControlPlaneGracefulShutdown(ctx, input); err != nil {
				if input.ForceUnreachable {
					logger.Warn("control-plane graceful shutdown failed, continuing due to force_unreachable", "error", err)
				} else {
					return false, fmt.Errorf("failed to wait for control-plane graceful shutdown: %w", err)
				}
			}
		} else {
			logger.Info("Skipping control-plane graceful shutdown: node never joined", "nodeID", input.NodeID, "nodeName", node.Name)
			waitForInFlightKubeadmJoin(ctx, node)
		}

		if err := removeControlPlaneEtcdMember(ctx, input, cluster.ID, node); err != nil {
			return false, fmt.Errorf("failed to remove etcd member for control-plane node: %w", err)
		}
	}

	// Give kubeadm a bounded, best-effort chance to clean the machine before
	// deleting it. Its failure must not prevent the subsequent provider deletion.
	attemptKubeadmReset(ctx, input.NodeID, isControlPlane)

	return true, nil
}

// resetNodeForClusterTeardown handles the node-local reset for whole-cluster teardown.
// There is no surviving Kubernetes or etcd cluster to update in this path, so it
// skips drain, kube Node deletion, and explicit etcd member removal. It still
// performs kubeadm reset to clear local kubeadm/kubelet state and reduce zombie-node
// risk if the machine, disk, or repair workflow survives long enough for agent.
func resetNodeForClusterTeardown(ctx workflow.Context, input TeardownNodeInput) error {
	isControlPlane, err := isControlPlaneNode(ctx, input.NodeID)
	if err != nil {
		return fmt.Errorf("failed to check if node is a control-plane node: %w", err)
	}

	attemptKubeadmReset(ctx, input.NodeID, isControlPlane)

	return nil
}

// hasJoinedControlPlaneNodeExcluding reports whether a joined control-plane node
// other than excludeNodeID survives the current teardown. The target cannot keep
// the tenant API available or serve as the etcd-removal runbook executor while it
// is being removed.
//
// A node already marked Deleting does not count as a survivor and can't be relied on.
func hasJoinedControlPlaneNodeExcluding(ctx workflow.Context, clusterID, excludeNodeID uuid.UUID) (bool, error) {
	var a *activities.Activities

	var cpNodes []db.Node
	if err := workflow.ExecuteActivity(withDBOptions(ctx), a.ListControlPlaneNodes, clusterID).Get(ctx, &cpNodes); err != nil {
		return false, fmt.Errorf("failed to list control plane nodes: %w", err)
	}

	for _, cpNode := range cpNodes {
		if cpNode.ID == excludeNodeID {
			continue
		}
		if cpNode.Conditions.Deleting.Status == db.ConditionStatusTrue {
			continue
		}
		if cpNode.Conditions.Joined.Status == db.ConditionStatusTrue {
			return true, nil
		}
	}

	return false, nil
}

func drainNode(ctx workflow.Context, input TeardownNodeInput, node db.Node, isControlPlane bool) error {
	logger := workflow.GetLogger(ctx)
	var a *activities.Activities

	forceDrainOnFailure := !isControlPlane || input.ForceUnreachable

	logger.Info("Draining node", "nodeID", input.NodeID, "nodeName", node.Name, "forceDrainOnFailure", forceDrainOnFailure)
	if err := workflow.ExecuteActivity(
		workflow.WithActivityOptions(ctx, drainActivityOptions(forceDrainOnFailure)),
		a.DrainKubeNode,
		activities.DrainKubeNodeInput{
			NodeID:              input.NodeID,
			ForceDrainOnFailure: forceDrainOnFailure,
		},
	).Get(ctx, nil); err != nil {
		if input.ForceUnreachable {
			logger.Warn("Kubernetes node drain failed, continuing due to ForceUnreachable", "error", err)
			return nil
		}
		return fmt.Errorf("failed to drain Kubernetes node: %w", err)
	}

	logger.Info("Node drained successfully", "nodeID", input.NodeID, "nodeName", node.Name)
	return nil
}

// drainActivityOptions returns the options of the drain activity. A drain that
// cannot force-delete pods retries with no limit. A failed control-plane teardown
// starts again with ForceUnreachable, and that drain force-deletes pods.
func drainActivityOptions(forceDrainOnFailure bool) workflow.ActivityOptions {
	maximumAttempts := int32(0)
	if forceDrainOnFailure {
		maximumAttempts = forceDrainMaxAttempts
	}

	return workflow.ActivityOptions{
		StartToCloseTimeout: drainNodeActivityTimeout,
		HeartbeatTimeout:    1 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval: 1 * time.Minute,
			MaximumInterval: 5 * time.Minute,
			MaximumAttempts: maximumAttempts,
		},
	}
}

func deleteKubeNode(ctx workflow.Context, input TeardownNodeInput) error {
	logger := workflow.GetLogger(ctx)
	var a *activities.Activities

	logger.Info("Deleting kube node", "nodeID", input.NodeID)
	activityOptions := workflow.ActivityOptions{
		StartToCloseTimeout: 1 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    5 * time.Second,
			MaximumInterval:    1 * time.Minute,
			BackoffCoefficient: 2,
			MaximumAttempts:    3,
		},
	}
	if err := workflow.ExecuteActivity(
		workflow.WithActivityOptions(ctx, activityOptions),
		a.DeleteKubeNode,
		activities.DeleteKubeNodeInput{NodeID: input.NodeID},
	).Get(ctx, nil); err != nil {
		return fmt.Errorf("failed to delete Kubernetes node: %w", err)
	}

	logger.Info("Kube node deleted successfully", "nodeID", input.NodeID)
	return nil
}

func removeControlPlaneEtcdMember(ctx workflow.Context, input TeardownNodeInput, clusterID uuid.UUID, node db.Node) error {
	logger := workflow.GetLogger(ctx)

	logger.Info("Removing etcd member", "nodeID", input.NodeID, "nodeName", node.Name)
	var a *activities.Activities
	if err := workflow.ExecuteActivity(
		withEtcdMemberRemovalOptions(ctx),
		a.RemoveEtcdMember,
		activities.EtcdMemberRemovalInput{
			ClusterID:        clusterID,
			TargetNodeID:     input.NodeID,
			TargetMemberName: node.Name,
		},
	).Get(ctx, nil); err != nil {
		return fmt.Errorf("failed to remove etcd member: %w", err)
	}

	logger.Info("Etcd member removed successfully", "nodeID", input.NodeID, "nodeName", node.Name)
	return nil
}

const (
	kubeadmJoinIdleChangeID = "teardown-wait-kubeadm-join-idle"

	// kubeadmJoinIdleTimeout bounds the wait on an agent that can't cancel the
	// join. It is longer than kubeadm's own join timeouts add up to, so a join
	// still reported past it is a stale status left by an agent restart, which
	// also stopped the kubeadm process.
	kubeadmJoinIdleTimeout          = 30 * time.Minute
	kubeadmJoinIdlePollInterval     = 10 * time.Second
	kubeadmJoinIdleUnreachableAfter = 2 * time.Minute
)

// waitForInFlightKubeadmJoin tries to stop a kubeadm join the agent may still
// be running on a control-plane node that never joined. Canceling JoinNode doesn't
// stop it, and a join that hasn't reached etcd-join would add the etcd member
// back after removeControlPlaneEtcdMember, for a machine about to be deleted.
// The activity cancels the join on the agent, and waits it out on an agent that
// can't. Teardown goes on whatever the outcome; the activity logs which one it
// was. A node that never reached ReadyToJoin never started a join. Best
// effort, like attemptKubeadmReset.
func waitForInFlightKubeadmJoin(ctx workflow.Context, node db.Node) {
	if workflow.GetVersion(ctx, kubeadmJoinIdleChangeID, workflow.DefaultVersion, 1) == workflow.DefaultVersion ||
		node.Conditions.ReadyToJoin.Status != db.ConditionStatusTrue {
		return
	}

	logger := workflow.GetLogger(ctx)
	if err := updateNodeDeletingMessage(ctx, node.ID, "Waiting for an in-flight kubeadm join to finish"); err != nil {
		logger.Warn("Failed to update node conditions", "nodeID", node.ID, "error", err)
	}

	var a *activities.Activities
	options := workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		// Schedule-to-close, so a retry after a lost worker doesn't restart the cap.
		ScheduleToCloseTimeout: kubeadmJoinIdleTimeout + 5*time.Minute,
		HeartbeatTimeout:       2 * time.Minute,
		RetryPolicy:            &temporal.RetryPolicy{MaximumAttempts: 3},
	})
	if err := workflow.ExecuteActivity(options, a.WaitForKubeadmJoinIdle, activities.WaitForKubeadmJoinIdleInput{
		NodeID:           node.ID,
		Timeout:          kubeadmJoinIdleTimeout,
		PollInterval:     kubeadmJoinIdlePollInterval,
		UnreachableAfter: kubeadmJoinIdleUnreachableAfter,
	}).Get(ctx, nil); err != nil {
		logger.Warn("Waiting for an in-flight kubeadm join failed; continuing teardown", "nodeID", node.ID, "nodeName", node.Name, "error", err)
	}
}

// Make a best effort to kubeadm reset the node.
// This is to reduce the risk of leaving the node in a state that prevents it from being re-provisioned (zombie node).
// However this is not a critical operation, dead nodes are not reachable, and we should not fail the teardown node workflow if it fails.
func attemptKubeadmReset(ctx workflow.Context, nodeID uuid.UUID, isControlPlane bool) {
	logger := workflow.GetLogger(ctx)

	var a *activities.Activities

	var skipPhases []string
	if isControlPlane {
		// The controller handles etcd member removal explicitly for live CP teardown, and skips it
		// entirely for whole-cluster teardown, so kubeadm reset must not run its own
		// remove-etcd-member phase.
		skipPhases = []string{removeEtcdMember}
	}

	logger.Info("Attempting best effort kubeadm reset", "nodeID", nodeID, "skipPhases", skipPhases)
	err := workflow.ExecuteActivity(
		withKubeadmResetOptions(ctx),
		a.KubeadmReset,
		activities.KubeadmResetInput{
			NodeID:                       nodeID,
			SkipPhases:                   skipPhases,
			NodeDeletingConditionMessage: "Attempting kubeadm reset",
		},
	).Get(ctx, nil)
	if err != nil {
		logger.Warn("Best effort kubeadm reset failed, continuing teardown node workflow", "nodeID", nodeID, "skipPhases", skipPhases, "error", err)
	}
}

func teardownCAPIMachine(ctx workflow.Context, nodeID uuid.UUID, machineHealthIssue *MachineHealthIssue, forceUnreachable bool) error {
	var a *activities.Activities

	var capiMachineHealthIssue *string
	if machineHealthIssue != nil {
		data, err := json.Marshal(machineHealthIssue)
		if err != nil {
			// Fall back to summary-only so teardown is never blocked by a marshal failure.
			capiMachineHealthIssue = &machineHealthIssue.Summary
		} else {
			s := string(data)
			capiMachineHealthIssue = &s
		}
	}

	if err := workflow.ExecuteActivity(
		withK8sDeleteWaitOptions(ctx),
		a.DeleteCAPIMachineForNode,
		activities.DeleteCAPIMachineForNodeInput{
			NodeID:             nodeID,
			MachineHealthIssue: capiMachineHealthIssue,
			ForceUnreachable:   forceUnreachable,
		},
	).Get(ctx, nil); err != nil {
		return fmt.Errorf("failed to delete capi machine: %w", err)
	}

	return nil
}

func waitForCAPIMachinePreTerminate(ctx workflow.Context, nodeID uuid.UUID) error {
	var a *activities.Activities
	if err := workflow.ExecuteActivity(withK8sDeleteWaitOptions(ctx), a.WaitForCAPIMachinePreTerminate, activities.WaitForCAPIMachinePreTerminateInput{NodeID: nodeID}).Get(ctx, nil); err != nil {
		return fmt.Errorf("failed to wait for CAPI Machine pre-terminate: %w", err)
	}
	return nil
}

func releaseCAPIMachinePreTerminateHook(ctx workflow.Context, nodeID uuid.UUID) error {
	var a *activities.Activities
	if err := workflow.ExecuteActivity(withDBOptions(ctx), a.ReleaseCAPIMachinePreTerminateHook, activities.ReleaseCAPIMachinePreTerminateHookInput{NodeID: nodeID}).Get(ctx, nil); err != nil {
		return fmt.Errorf("failed to release CAPI Machine pre-terminate hook: %w", err)
	}
	return nil
}

func waitForCAPIMachineDeletion(ctx workflow.Context, nodeID uuid.UUID) error {
	var a *activities.Activities
	if err := workflow.ExecuteActivity(withK8sDeleteWaitOptions(ctx), a.WaitForCAPIMachineDeletion, activities.WaitForCAPIMachineDeletionInput{NodeID: nodeID}).Get(ctx, nil); err != nil {
		return fmt.Errorf("failed to wait for CAPI Machine deletion: %w", err)
	}
	return nil
}

func cancelNodeProvisionWorkflow(ctx workflow.Context, nodeID uuid.UUID) error {
	if err := updateNodeDeletingMessage(ctx, nodeID, "Canceling provision workflow"); err != nil {
		return fmt.Errorf("failed to update node conditions: %w", err)
	}

	// Cancel the node provision workflow if it exists
	provisionWorkflowID := fmt.Sprintf("%s%s", constants.ProvisionNodeWorkflowPrefix, nodeID)
	if err := workflow.RequestCancelExternalWorkflow(ctx, provisionWorkflowID, "").Get(ctx, nil); err != nil {
		var notFound *temporal.UnknownExternalWorkflowExecutionError
		if !errors.As(err, &notFound) {
			return fmt.Errorf("failed to cancel provision workflow: %w", err)
		}
		// Workflow doesn't exist, which we'll consider to be a successful cancellation
	}

	return nil
}

// cancelNodeJoinWorkflow cancels the node's JoinNode workflow. Note this stops
// only controller-side orchestration: the agent runs kubeadm join out-of-band in its
// own goroutine, so a join already in flight is not interrupted by this cancel.
// For a control-plane node that never joined, waitForInFlightKubeadmJoin stops
// it before the etcd member is removed. The subsequent kubeadm reset
// reconciles the node's local state, overriding whatever the join goroutine left.
func cancelNodeJoinWorkflow(ctx workflow.Context, nodeID uuid.UUID) error {
	if err := updateNodeDeletingMessage(ctx, nodeID, "Canceling join workflow"); err != nil {
		return fmt.Errorf("failed to update node conditions: %w", err)
	}

	joinWorkflowID := fmt.Sprintf("%s%s", constants.JoinNodeWorkflowPrefix, nodeID)
	if err := workflow.RequestCancelExternalWorkflow(ctx, joinWorkflowID, "").Get(ctx, nil); err != nil {
		var notFound *temporal.UnknownExternalWorkflowExecutionError
		if !errors.As(err, &notFound) {
			return fmt.Errorf("failed to cancel join workflow: %w", err)
		}
		// Workflow doesn't exist, which we'll consider to be a successful cancellation
	}

	return nil
}

func cancelNodeRebootWorkflow(ctx workflow.Context, nodeID uuid.UUID) error {
	if err := updateNodeDeletingMessage(ctx, nodeID, "Canceling reboot workflow"); err != nil {
		return fmt.Errorf("failed to update node conditions: %w", err)
	}

	rebootWorkflowID := fmt.Sprintf("%s%s", constants.RebootNodeWorkflowPrefix, nodeID)
	if err := workflow.RequestCancelExternalWorkflow(ctx, rebootWorkflowID, "").Get(ctx, nil); err != nil {
		var notFound *temporal.UnknownExternalWorkflowExecutionError
		if !errors.As(err, &notFound) {
			return fmt.Errorf("failed to cancel reboot workflow: %w", err)
		}
		// Workflow doesn't exist, which we'll consider to be a successful cancellation
	}

	return nil
}

func withEtcdMemberRemovalOptions(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout: 5 * time.Minute,
		HeartbeatTimeout:    defaultRunbookActivityHeartbeatTimeout(),
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval: 1 * time.Minute,
			MaximumInterval: 5 * time.Minute,
			MaximumAttempts: 3,
		},
	})
}

func withKubeadmResetOptions(ctx workflow.Context) workflow.Context {
	return workflow.WithActivityOptions(ctx, workflow.ActivityOptions{
		StartToCloseTimeout:    7 * time.Minute,
		ScheduleToCloseTimeout: 23 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			// Kubeadm reset usually completes quickly but can take several
			// minutes. Match SWE's bounded retry window:
			// 7m + 30s + 7m + 30s + 7m ~= 22m, with 1m buffer.
			InitialInterval: 30 * time.Second,
			MaximumInterval: 30 * time.Second,
			MaximumAttempts: 3,
		},
	})
}

func runTeardownHooks(ctx workflow.Context, input TeardownNodeInput, hookType HookType) error {
	var a *activities.Activities

	logger := workflow.GetLogger(ctx)
	nodeID := input.NodeID

	var configProfile activities.ConfigProfile
	if err := workflow.ExecuteActivity(withDBOptions(ctx), a.GetNodeConfigProfile, activities.GetNodeConfigProfileInput{
		NodeID: nodeID,
	}).Get(ctx, &configProfile); err != nil {
		return fmt.Errorf("failed to get config profile: %w", err)
	}

	var hooks []*activities.HookSpec
	switch hookType {
	case BeforeRemoveNode:
		hooks = configProfile.Hooks.BeforeRemoveNode
	case AfterRemoveNode:
		hooks = configProfile.Hooks.AfterRemoveNode
	default:
		return fmt.Errorf("invalid teardown hook type: %s", hookType)
	}

	if len(hooks) == 0 {
		return nil
	}

	// Get node name for the runbooks
	var node db.Node
	if err := workflow.ExecuteActivity(withDBOptions(ctx), a.GetNode, nodeID).Get(ctx, &node); err != nil {
		return fmt.Errorf("failed to get node: %w", err)
	}

	// Get the cluster for this node
	var cluster db.Cluster
	if err := workflow.ExecuteActivity(withDBOptions(ctx), a.GetClusterForNode, nodeID).Get(ctx, &cluster); err != nil {
		return fmt.Errorf("failed to get cluster for node: %w", err)
	}

	// Teardown hooks run as cluster runbooks, which need a joined control-plane
	// node other than the target to execute them: the target is being removed and,
	// when it is the unreachable node an operator is force-deleting, dispatching
	// the hook to it wedges the teardown. Same reasoning as the live-removal skip
	// in prepareNodeForInfrastructureDeletion; this also covers the
	// never-provisioned cluster, where no API server ever existed to run kubectl against.
	hasSurvivingJoinedCP, err := hasJoinedControlPlaneNodeExcluding(ctx, cluster.ID, nodeID)
	if err != nil {
		return err
	}
	if !hasSurvivingJoinedCP {
		logger.Info("Skipping teardown hooks: no surviving joined control plane node to execute them",
			"hookType", hookType, "nodeID", nodeID, "clusterID", cluster.ID)
		return nil
	}

	// The default policy retries a failing hook forever. That is the right
	// behavior for a healthy node — the hooks protect data (CNPG switchover,
	// Longhorn replica migration) and must not be skipped silently. But when the
	// operator has declared the node unreachable, the hooks' own waits can never
	// be satisfied: evict-cnpg-node blocks on PVCs whose owning pod will never
	// terminate because the kubelet is gone. Bound the retries so the tolerate
	// branch below is actually reachable instead of the workflow spinning
	// forever.
	maximumAttempts := int32(0)
	if input.ForceUnreachable {
		maximumAttempts = forceUnreachableHookMaxAttempts
	}
	execRunbookActivityOptions := workflow.ActivityOptions{
		StartToCloseTimeout: 35 * time.Minute,
		HeartbeatTimeout:    defaultRunbookActivityHeartbeatTimeout(),
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval: 1 * time.Minute,
			MaximumInterval: 5 * time.Minute,
			MaximumAttempts: maximumAttempts,
		},
	}

	for _, hook := range hooks {
		if hook == nil || hook.Runbook == nil {
			return fmt.Errorf("invalid hook configuration: hook or hook.Runbook is nil")
		}
		if err := workflow.ExecuteActivity(
			workflow.WithActivityOptions(ctx, execRunbookActivityOptions),
			a.ExecuteClusterRunbook,
			activities.ExecuteClusterRunbookInput{
				ClusterID:     cluster.ID,
				RunbookName:   hook.Runbook.Name,
				RunbookEnv:    teardownHookRunbookEnv(hook.Runbook.Env, input.ForceUnreachable),
				RunbookArgs:   []string{node.Name},
				ExcludeNodeID: &nodeID,
			},
		).Get(ctx, nil); err != nil {
			if input.ForceUnreachable {
				logger.Warn("teardown hook runbook failed, continuing due to force_unreachable",
					"hookType", hookType, "runbook", hook.Runbook.Name, "nodeID", nodeID, "error", err)
				continue
			}
			return fmt.Errorf("failed to run %s runbook %s: %w", hookType, hook.Runbook.Name, err)
		}
	}

	return nil
}

// teardownHookRunbookEnv returns the environment for a teardown hook runbook,
// adding FORCE_UNREACHABLE when the operator has declared the node unreachable
// so hooks can take a dead-node code path instead of waiting on the target. The
// hook's configured environment is copied rather than mutated: it is owned by
// the cached config profile and shared across executions.
func teardownHookRunbookEnv(hookEnv map[string]string, forceUnreachable bool) map[string]string {
	if !forceUnreachable {
		return hookEnv
	}

	env := make(map[string]string, len(hookEnv)+1)
	maps.Copy(env, hookEnv)
	env[forceUnreachableRunbookEnvKey] = runbookEnvTrue

	return env
}

func updateNodeDeletingMessage(ctx workflow.Context, nodeID uuid.UUID, message string) error {
	var a *activities.Activities

	return workflow.ExecuteActivity(withDBOptions(ctx), a.UpdateNodeConditions, activities.NodeConditionsUpdate{
		NodeID: nodeID,
		Conditions: activities.NodeConditions{
			Deleting: &activities.ConditionUpdate{
				Status:  db.ConditionStatusTrue,
				Message: message,
			},
		},
	}).Get(ctx, nil)
}

// tryApplyNodeTerminatingLabels is a best effort to apply terminating labels to a node.
// The LabelNode activity will fail if no control plane nodes have joined the cluster yet.
// This may occur during initial setup of a cluster, and we still need the ability to delete nodes.
func tryApplyNodeTerminatingLabels(ctx workflow.Context, input TeardownNodeInput, labels ...string) {
	var a *activities.Activities

	logger := workflow.GetLogger(ctx)

	activityOptions := workflow.ActivityOptions{
		StartToCloseTimeout: 1 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			MaximumAttempts: 3, // This is best effort, so limit the retries
		},
	}

	err := workflow.ExecuteActivity(
		workflow.WithActivityOptions(ctx, activityOptions),
		a.LabelNode,
		activities.LabelNodeInput{
			NodeID: input.NodeID,
			Labels: labels,
		},
	).Get(ctx, nil)

	if err != nil {
		logger.Warn("failed to apply label to node", "error", err)
	} else {
		logger.Debug("applied label to node", "nodeID", input.NodeID, "labels", labels)
	}
}
