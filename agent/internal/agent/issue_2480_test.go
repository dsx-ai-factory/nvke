// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"path/filepath"
	"testing"
)

type delayedCompletionWrite struct {
	*JSONFilePersister
	entered chan struct{}
	resume  chan struct{}
}

func (p *delayedCompletionWrite) Persist(status *NodeStatus) error {
	if status.NodeAgentOperations["op-1"].Phase == NodeAgentOperationPhaseSucceeded && len(status.Bundles) == 0 {
		close(p.entered)
		<-p.resume
	}
	return p.JSONFilePersister.Persist(status)
}

func TestCompletionWritePreservesNewerBundleStatus(t *testing.T) {
	p := &delayedCompletionWrite{
		JSONFilePersister: &JSONFilePersister{Path: filepath.Join(t.TempDir(), "state.json")},
		entered:           make(chan struct{}),
		resume:            make(chan struct{}),
	}
	op := NodeAgentOperation{ID: "op-1", Type: "test", Phase: NodeAgentOperationPhaseRunning}
	server := &NodeAgentServer{
		Persister:  p,
		NodeStatus: &NodeStatus{NodeAgentOperations: map[string]NodeAgentOperation{op.ID: op}},
	}
	done := make(chan struct{})
	go func() {
		server.finishNodeAgentOperation(op.ID, nil)
		close(done)
	}()

	<-p.entered
	server.AppendBundleToStatus(&Bundle{Name: "bundle-1"})
	server.PersistNodeStatus()

	before, err := p.LoadFromStateFile()
	close(p.resume)
	<-done
	if err != nil || len(before.Bundles) != 1 {
		t.Fatalf("bundle write failed: status=%+v, err=%v", before, err)
	}
	after, err := p.LoadFromStateFile()
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Bundles) != 1 {
		t.Fatalf("bundles before completion write=%d, after=%d", len(before.Bundles), len(after.Bundles))
	}
	finished, ok := after.NodeAgentOperations["op-1"]
	if !ok || finished.Phase != NodeAgentOperationPhaseSucceeded {
		t.Fatalf("operation phase = %v, present = %v", finished.Phase, ok)
	}
}
