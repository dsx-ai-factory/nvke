// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type failingOperationPersister struct{}

func (p *failingOperationPersister) Persist(*NodeStatus) error {
	return errors.New("persist failed")
}

func (p *failingOperationPersister) LoadFromStateFile() (*NodeStatus, error) {
	return &NodeStatus{}, nil
}

func TestStartNodeAgentOperationDoesNotPublishBeforePersist(t *testing.T) {
	server := &NodeAgentServer{
		NodeStatus: &NodeStatus{},
		Persister:  &failingOperationPersister{},
	}

	_, err := server.startNodeAgentOperation(nodeAgentOperationSpec{
		ID:   "op-1",
		Type: "test-operation",
	}, func(context.Context, nodeAgentOperationProgress) error {
		return nil
	})

	assert.Error(t, err)
	assert.Equal(t, codes.Internal, status.Code(err))
	assert.Empty(t, server.NodeStatus.NodeAgentOperations)
	assert.Empty(t, server.activeOperations)
}

func TestStartNodeAgentOperationRejectsConflictingAttempts(t *testing.T) {
	for _, tt := range []struct {
		name               string
		active             bool
		replaceInterrupted bool
		id                 string
	}{
		{"same inactive ID requires explicit recovery", false, false, "prior"},
		{"fresh ID requires explicit recovery", false, false, "fresh"},
		{"active worker cannot be replaced", true, true, "fresh"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := &MockPersister{}
			prior := NodeAgentOperation{ID: "prior", Type: "test", Phase: NodeAgentOperationPhaseRunning}
			server := &NodeAgentServer{
				NodeStatus: &NodeStatus{NodeAgentOperations: map[string]NodeAgentOperation{prior.ID: prior}},
				Persister:  p,
			}
			if tt.active {
				server.activeOperations = map[string]struct{}{prior.ID: {}}
			}

			_, err := server.startNodeAgentOperation(nodeAgentOperationSpec{
				ID: tt.id, Type: prior.Type, ReplaceInterrupted: tt.replaceInterrupted,
			}, func(context.Context, nodeAgentOperationProgress) error {
				return errors.New("conflicting operation must not run")
			})
			assert.Equal(t, codes.FailedPrecondition, status.Code(err))
			assert.False(t, p.WasCalled())
			assert.Equal(t, map[string]NodeAgentOperation{prior.ID: prior}, server.NodeStatus.NodeAgentOperations)
		})
	}
}
