// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// transientPersister fails its first Persist (a transient disk error, a full
// volume), then stores the snapshot it is handed.
type transientPersister struct {
	failures int
	saved    *NodeStatus
}

func (p *transientPersister) Persist(status *NodeStatus) error {
	if p.failures > 0 {
		p.failures--
		return errors.New("persist failed")
	}
	snapshot := cloneNodeStatus(status)
	p.saved = &snapshot
	return nil
}

func (p *transientPersister) LoadFromStateFile() (*NodeStatus, error) {
	if p.saved == nil {
		return &NodeStatus{}, nil
	}
	return p.saved, nil
}

// A transient Persist failure while settling an interrupted static-pod parking
// operation must leave the record non-terminal in memory (#2487). Settled in
// memory before the write, the retry found nothing left to settle, skipped
// Persist, and reported success while state.json still said running - a
// restart then resurrected the operation as running.
func TestFailInterruptedStaticPodParkingOperationsLeavesTheRecordRetryableOnPersistFailure(t *testing.T) {
	s, _ := etcdRestartTestServer(t, &fakeEtcdMemberClient{members: testEtcdMembersThree(), localID: 2, leaderID: 1})
	persister := &transientPersister{failures: 1}
	s.Persister = persister
	s.NodeStatus.NodeAgentOperations = runningEtcdDefragRecord()

	interrupted := s.interruptedStaticPodParkingOperations()
	require.Len(t, interrupted, 1, "precondition: the defrag record is interrupted")

	require.Error(t, s.failInterruptedStaticPodParkingOperations(context.Background(), interrupted))
	assert.Equal(t, NodeAgentOperationPhaseRunning, s.NodeStatus.NodeAgentOperations["defrag-1"].Phase,
		"a record whose persist failed must stay non-terminal in memory, or the retry cannot see it")

	// The retry: the same record is still interrupted, and this write lands.
	interrupted = s.interruptedStaticPodParkingOperations()
	require.Len(t, interrupted, 1, "the retry must still see the operation as interrupted")
	require.NoError(t, s.failInterruptedStaticPodParkingOperations(context.Background(), interrupted))

	assert.Equal(t, NodeAgentOperationPhaseFailed, s.NodeStatus.NodeAgentOperations["defrag-1"].Phase)
	require.NotNil(t, persister.saved)
	assert.Equal(t, NodeAgentOperationPhaseFailed, persister.saved.NodeAgentOperations["defrag-1"].Phase,
		"the written state must record the failed phase, or a restart resurrects the operation as running")
}
