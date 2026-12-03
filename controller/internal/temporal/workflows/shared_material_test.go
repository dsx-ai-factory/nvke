// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/activities"
)

// historyBuilder writes a minimal recorded workflow history: each activity
// completes in its own workflow task, and a version marker shares the workflow
// task of the command that follows it.
type historyBuilder struct {
	t        *testing.T
	events   []*historypb.HistoryEvent
	lastTask int64
}

func newHistoryBuilder(t *testing.T, workflowType string, input any) *historyBuilder {
	t.Helper()
	h := &historyBuilder{t: t}
	h.add(enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED).Attributes = &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
		WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
			WorkflowType: &commonpb.WorkflowType{Name: workflowType},
			TaskQueue:    &taskqueuepb.TaskQueue{Name: "replay"},
			Input:        h.payloads(input),
		},
	}
	h.workflowTask()
	return h
}

func (h *historyBuilder) payloads(values ...any) *commonpb.Payloads {
	h.t.Helper()
	p, err := converter.GetDefaultDataConverter().ToPayloads(values...)
	require.NoError(h.t, err)
	return p
}

func (h *historyBuilder) add(eventType enumspb.EventType) *historypb.HistoryEvent {
	event := &historypb.HistoryEvent{EventId: int64(len(h.events) + 1), EventTime: timestamppb.Now(), EventType: eventType}
	h.events = append(h.events, event)
	return event
}

func (h *historyBuilder) workflowTask() {
	scheduled := h.add(enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED)
	scheduled.Attributes = &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{
		WorkflowTaskScheduledEventAttributes: &historypb.WorkflowTaskScheduledEventAttributes{TaskQueue: &taskqueuepb.TaskQueue{Name: "replay"}},
	}
	started := h.add(enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED)
	started.Attributes = &historypb.HistoryEvent_WorkflowTaskStartedEventAttributes{
		WorkflowTaskStartedEventAttributes: &historypb.WorkflowTaskStartedEventAttributes{ScheduledEventId: scheduled.GetEventId()},
	}
	completed := h.add(enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED)
	completed.Attributes = &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{
		WorkflowTaskCompletedEventAttributes: &historypb.WorkflowTaskCompletedEventAttributes{
			ScheduledEventId: scheduled.GetEventId(),
			StartedEventId:   started.GetEventId(),
		},
	}
	h.lastTask = completed.GetEventId()
}

func (h *historyBuilder) marker(changeID string) *historyBuilder {
	h.add(enumspb.EVENT_TYPE_MARKER_RECORDED).Attributes = &historypb.HistoryEvent_MarkerRecordedEventAttributes{
		MarkerRecordedEventAttributes: &historypb.MarkerRecordedEventAttributes{
			MarkerName: "Version",
			Details: map[string]*commonpb.Payloads{
				"change-id": h.payloads(changeID),
				"version":   h.payloads(1),
				// No search-attribute upsert event follows the marker.
				"version-search-attribute-updated": h.payloads(false),
			},
			WorkflowTaskCompletedEventId: h.lastTask,
		},
	}
	return h
}

// schedule records an activity scheduled by the last workflow task.
func (h *historyBuilder) schedule(activityType string) *historypb.HistoryEvent {
	scheduled := h.add(enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED)
	// The SDK numbers activities by the event ID their schedule command takes.
	scheduled.Attributes = &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
		ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{
			ActivityId:                   strconv.FormatInt(scheduled.GetEventId(), 10),
			ActivityType:                 &commonpb.ActivityType{Name: activityType},
			TaskQueue:                    &taskqueuepb.TaskQueue{Name: "replay"},
			WorkflowTaskCompletedEventId: h.lastTask,
		},
	}
	return scheduled
}

// activity records an activity that completed with result, and the workflow
// task that follows it.
func (h *historyBuilder) activity(activityType string, result any) *historyBuilder {
	scheduled := h.schedule(activityType)
	started := h.add(enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED)
	started.Attributes = &historypb.HistoryEvent_ActivityTaskStartedEventAttributes{
		ActivityTaskStartedEventAttributes: &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: scheduled.GetEventId()},
	}
	completed := &historypb.ActivityTaskCompletedEventAttributes{ScheduledEventId: scheduled.GetEventId(), StartedEventId: started.GetEventId()}
	if result != nil {
		completed.Result = h.payloads(result)
	}
	h.add(enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED).Attributes = &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{
		ActivityTaskCompletedEventAttributes: completed,
	}
	h.workflowTask()
	return h
}

// pending returns the history with activityType scheduled by the last
// workflow task and not yet finished: a workflow still running.
func (h *historyBuilder) pending(activityType string) *historypb.History {
	h.schedule(activityType)
	return &historypb.History{Events: h.events}
}

// joinNodeHistory is a control-plane JoinNode that has joined and is marking
// the node joined, recorded with or without the shared-material relay.
func joinNodeHistory(t *testing.T, relay bool) *historypb.History {
	t.Helper()
	clusterID, nodeID := uuid.New(), uuid.New()
	node := db.Node{ID: nodeID, ClusterID: clusterID, Name: "cp-1", ControlPlane: true}
	h := newHistoryBuilder(t, "JoinNode", JoinNodeInput{NodeID: nodeID}).
		activity("GetNodePoolForNode", db.NodePool{ClusterID: clusterID, ControlPlane: true}).
		activity("GetClusterForNode", db.Cluster{ID: clusterID, Name: "cluster"}).
		activity("GetNodeProvisioningContext", activities.NodeProvisioningContext{NodeID: nodeID, ControlPlane: true}).
		activity("GetNode", node).
		activity("GetNode", node).
		activity("RemoveEtcdMember", nil).
		activity("KubeadmReset", activities.KubeadmResetResult{})
	if relay {
		h.marker(sharedMaterialDeliverChangeID).activity("DeliverSharedMaterial", nil)
	}
	return h.activity("KubeadmJoin", activities.KubeadmJoinResult{NodeName: node.Name}).
		pending("UpdateNodeConditions")
}

// JoinNode histories recorded before the relay replay without it, and
// histories with the relay replay with it.
func TestSharedMaterialRelayReplaysRecordedHistories(t *testing.T) {
	tests := map[string]bool{
		"recorded before the relay": false,
		"recorded with the relay":   true,
	}
	for name, relay := range tests {
		t.Run(name, func(t *testing.T) {
			replayer := worker.NewWorkflowReplayer()
			replayer.RegisterWorkflow(JoinNode)
			require.NoError(t, replayer.ReplayWorkflowHistory(nil, joinNodeHistory(t, relay)))
		})
	}
}

// startedActivities records the type of each activity attempt in order.
func startedActivities(env *testsuite.TestWorkflowEnvironment) *[]string {
	var started []string
	env.SetOnActivityStartedListener(func(info *activity.Info, _ context.Context, _ converter.EncodedValues) {
		started = append(started, info.ActivityType.Name)
	})
	return &started
}

// joinControlPlaneMocks mocks a bounded control-plane join of a node that is not
// joined yet, through post-join.
func joinControlPlaneMocks(env *testsuite.TestWorkflowEnvironment, node db.Node) {
	var a *activities.Activities
	env.OnActivity(a.GetNode, mock.Anything, node.ID).Return(node, nil)
	env.OnActivity(a.RemoveEtcdMember, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(a.KubeadmReset, mock.Anything, mock.Anything).Return(activities.KubeadmResetResult{}, nil)
	env.OnActivity(a.DeliverSharedMaterial, mock.Anything, activities.SharedMaterialInput{ClusterID: node.ClusterID, NodeID: node.ID}).Return(nil)
	env.OnActivity(a.UpdateNodeConditions, mock.Anything, mock.Anything).Return(nil)
	env.OnActivity(a.GetClusterForNode, mock.Anything, node.ID).Return(db.Cluster{
		ID: node.ClusterID, ProviderType: db.ProviderTypeCAPI,
		Capi: &db.CAPIClusterProvider{InfraCluster: []byte(`{"kind":"DockerCluster"}`)},
	}, nil)
	env.OnActivity(a.ApplyNodeMetadata, mock.Anything, mock.Anything).Return(activities.ApplyNodeMetadataResult{}, nil)
	env.OnActivity(a.VerifyControlPlaneRoleLabel, mock.Anything, node.ID).Return(nil)
	env.OnActivity(a.ConfigureKubeVip, mock.Anything, mock.Anything).Return(activities.ConfigureKubeVipResult{}, nil)
	env.OnActivity(a.TaintNode, mock.Anything, mock.Anything).Return(activities.TaintNodeResult{}, nil)
}

// joinSteps keeps the join steps of started, in order.
func joinSteps(started []string) []string {
	var steps []string
	for _, name := range started {
		switch name {
		case "KubeadmReset", "DeliverSharedMaterial", "KubeadmJoin":
			steps = append(steps, name)
		}
	}
	return steps
}

// A control-plane JoinNode delivers the shared material after the rejoin
// cleanup and before kubeadm join; a workflow recorded before the change ID
// does not.
func TestControlPlaneJoinDeliversSharedMaterialBeforeKubeadmJoin(t *testing.T) {
	type parameters struct {
		version workflow.Version
		want    []string
	}
	tests := map[string]parameters{
		"a new workflow delivers the material": {
			version: 1,
			want:    []string{"KubeadmReset", "DeliverSharedMaterial", "KubeadmJoin"},
		},
		"a workflow from before the relay does not": {
			version: workflow.DefaultVersion,
			want:    []string{"KubeadmReset", "KubeadmJoin"},
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			node := db.Node{ID: uuid.New(), ClusterID: uuid.New(), Name: "cp-1", ControlPlane: true}
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			env.OnGetVersion(sharedMaterialDeliverChangeID, workflow.DefaultVersion, 1).Return(params.version)
			joinControlPlaneMocks(env, node)
			var a *activities.Activities
			env.OnActivity(a.KubeadmJoin, mock.Anything, mock.Anything).Return(activities.KubeadmJoinResult{}, nil)
			started := startedActivities(env)

			env.ExecuteWorkflow(coreJoinTestWorkflow, activities.NodeProvisioningContext{NodeID: node.ID, ControlPlane: true})

			require.NoError(t, env.GetWorkflowError())
			require.Equal(t, params.want, joinSteps(*started))
		})
	}
}

func retriedJoinTestWorkflow(ctx workflow.Context, nodeCtx activities.NodeProvisioningContext) error {
	ctx = workflow.WithChildOptions(ctx, workflow.ChildWorkflowOptions{
		RetryPolicy: &temporal.RetryPolicy{InitialInterval: time.Second, MaximumAttempts: 2},
	})
	return workflow.ExecuteChildWorkflow(ctx, coreJoinTestWorkflow, nodeCtx).Get(ctx, nil)
}

// A join after a failed attempt receives the material again before its
// kubeadm join.
func TestControlPlaneJoinRetryReceivesSharedMaterialAgain(t *testing.T) {
	node := db.Node{ID: uuid.New(), ClusterID: uuid.New(), Name: "cp-1", ControlPlane: true}
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	env.RegisterWorkflow(coreJoinTestWorkflow)
	joinControlPlaneMocks(env, node)
	var a *activities.Activities
	env.OnActivity(a.KubeadmJoin, mock.Anything, mock.Anything).Return(activities.KubeadmJoinResult{}, errors.New("kubeadm join failed")).Once()
	env.OnActivity(a.KubeadmJoin, mock.Anything, mock.Anything).Return(activities.KubeadmJoinResult{}, nil).Once()
	started := startedActivities(env)

	env.ExecuteWorkflow(retriedJoinTestWorkflow, activities.NodeProvisioningContext{NodeID: node.ID, ControlPlane: true})

	require.NoError(t, env.GetWorkflowError())
	require.Equal(t, []string{
		"KubeadmReset", "DeliverSharedMaterial", "KubeadmJoin",
		"KubeadmReset", "DeliverSharedMaterial", "KubeadmJoin",
	}, joinSteps(*started))
}

// A failed delivery fails the join attempt before kubeadm join. A transient
// failure is retried within the activity's three attempts first.
func TestControlPlaneJoinStopsWhenSharedMaterialDeliveryFails(t *testing.T) {
	type parameters struct {
		err          error
		wantAttempts int
	}
	tests := map[string]parameters{
		"a transient failure": {
			err:          errors.New("node agent unavailable"),
			wantAttempts: 3,
		},
		"a failure a retry can't fix": {
			err:          temporal.NewNonRetryableApplicationError("node pinned to another cluster", "SharedMaterialRelayFailed", nil),
			wantAttempts: 1,
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			node := db.Node{ID: uuid.New(), ClusterID: uuid.New(), Name: "cp-1", ControlPlane: true}
			env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
			var a *activities.Activities
			env.OnActivity(a.GetNode, mock.Anything, node.ID).Return(node, nil)
			env.OnActivity(a.RemoveEtcdMember, mock.Anything, mock.Anything).Return(nil)
			env.OnActivity(a.KubeadmReset, mock.Anything, mock.Anything).Return(activities.KubeadmResetResult{}, nil)
			env.OnActivity(a.DeliverSharedMaterial, mock.Anything, activities.SharedMaterialInput{ClusterID: node.ClusterID, NodeID: node.ID}).
				Return(params.err)
			started := startedActivities(env)

			env.ExecuteWorkflow(coreJoinTestWorkflow, activities.NodeProvisioningContext{NodeID: node.ID, ControlPlane: true})

			require.ErrorContains(t, env.GetWorkflowError(), "failed to run the shared-material relay before kubeadm join")
			want := make([]string, 0, 1+params.wantAttempts)
			want = append(want, "KubeadmReset")
			for range params.wantAttempts {
				want = append(want, "DeliverSharedMaterial")
			}
			require.Equal(t, want, joinSteps(*started))
		})
	}
}

// A join that can't read its node runs no join step.
func TestControlPlaneJoinWithoutItsNodeRunsNoJoinStep(t *testing.T) {
	node := db.Node{ID: uuid.New(), ClusterID: uuid.New(), Name: "cp-1", ControlPlane: true}
	env := (&testsuite.WorkflowTestSuite{}).NewTestWorkflowEnvironment()
	var a *activities.Activities
	env.OnActivity(a.GetNode, mock.Anything, node.ID).
		Return(db.Node{}, temporal.NewNonRetryableApplicationError("node not found in database", "db.ErrNotFound", nil))
	started := startedActivities(env)

	env.ExecuteWorkflow(coreJoinTestWorkflow, activities.NodeProvisioningContext{NodeID: node.ID, ControlPlane: true})

	require.ErrorContains(t, env.GetWorkflowError(), "failed to check node joined status")
	require.Empty(t, joinSteps(*started))
}
