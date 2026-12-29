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

func TestFlushStatusKeepsNewerBundlesAndWritesHandlerOutcome(t *testing.T) {
	p := &JSONFilePersister{Path: filepath.Join(t.TempDir(), "state.json")}
	server := &NodeAgentServer{
		Persister: p,
		NodeStatus: &NodeStatus{
			PersistGeneration: 12,
			Status:            ReadyStatus,
			Bundles:           []Bundle{{Name: "bundle-1"}},
		},
	}
	handler := &NodeStatus{
		PersistGeneration: 10,
		Status:            ErrorStatus,
		ErrorMessage:      "kubeadm init failed",
		Phase:             InitPhase,
		KubeadmStatus:     "init failed",
		CNIPluginStatus:   ErrorStatus,
	}

	server.flushStatus(handler)

	if server.NodeStatus.PersistGeneration <= 12 {
		t.Fatalf("live generation = %d, want above 12", server.NodeStatus.PersistGeneration)
	}
	if len(server.NodeStatus.Bundles) != 1 || server.NodeStatus.Bundles[0].Name != "bundle-1" {
		t.Fatalf("live bundles = %+v", server.NodeStatus.Bundles)
	}
	loaded, err := p.LoadFromStateFile()
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != ErrorStatus || loaded.ErrorMessage != "kubeadm init failed" {
		t.Fatalf("stored outcome = %s %q", loaded.Status, loaded.ErrorMessage)
	}
	if loaded.KubeadmStatus != "init failed" || loaded.CNIPluginStatus != ErrorStatus {
		t.Fatalf("stored kubeadm/cni = %s %s", loaded.KubeadmStatus, loaded.CNIPluginStatus)
	}
	if len(loaded.Bundles) != 1 || loaded.PersistGeneration <= 12 {
		t.Fatalf("stored bundles=%d generation=%d", len(loaded.Bundles), loaded.PersistGeneration)
	}
}

func TestPersistKeepsNewerRunningOperationProgress(t *testing.T) {
	tests := []struct {
		name  string
		newer NodeAgentOperation
		older NodeAgentOperation
		want  NodeAgentOperation
	}{
		{
			name:  "both running",
			newer: NodeAgentOperation{ID: "op-1", Type: "bundle", Phase: NodeAgentOperationPhaseRunning, Step: "configuring", Result: "partial"},
			older: NodeAgentOperation{ID: "op-1", Type: "bundle", Phase: NodeAgentOperationPhaseRunning, Step: "installing", Result: "stale"},
			want:  NodeAgentOperation{ID: "op-1", Type: "bundle", Phase: NodeAgentOperationPhaseRunning, Step: "configuring", Result: "partial"},
		},
		{
			name:  "older finished",
			newer: NodeAgentOperation{ID: "op-1", Type: "bundle", Phase: NodeAgentOperationPhaseRunning, Step: "configuring", Result: "partial"},
			older: NodeAgentOperation{ID: "op-1", Type: "bundle", Phase: NodeAgentOperationPhaseSucceeded, Step: "succeeded", Result: "done"},
			want:  NodeAgentOperation{ID: "op-1", Type: "bundle", Phase: NodeAgentOperationPhaseSucceeded, Step: "succeeded", Result: "done"},
		},
		{
			name:  "newer finished",
			newer: NodeAgentOperation{ID: "op-1", Type: "bundle", Phase: NodeAgentOperationPhaseSucceeded, Step: "succeeded", Result: "done"},
			older: NodeAgentOperation{ID: "op-1", Type: "bundle", Phase: NodeAgentOperationPhaseRunning, Step: "installing", Result: "stale"},
			want:  NodeAgentOperation{ID: "op-1", Type: "bundle", Phase: NodeAgentOperationPhaseSucceeded, Step: "succeeded", Result: "done"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			persister := &JSONFilePersister{Path: filepath.Join(t.TempDir(), "state.json")}
			err := persister.Persist(&NodeStatus{
				PersistGeneration:   4,
				Bundles:             []Bundle{{Name: "bundle-1"}},
				NodeAgentOperations: map[string]NodeAgentOperation{tt.newer.ID: tt.newer},
			})
			if err != nil {
				t.Fatal(err)
			}
			err = persister.Persist(&NodeStatus{
				PersistGeneration:   2,
				NodeAgentOperations: map[string]NodeAgentOperation{tt.older.ID: tt.older},
			})
			if err != nil {
				t.Fatal(err)
			}
			loaded, err := persister.LoadFromStateFile()
			if err != nil {
				t.Fatal(err)
			}
			got, ok := loaded.NodeAgentOperations["op-1"]
			if !ok || got != tt.want {
				t.Fatalf("operation = %+v, present = %v", got, ok)
			}
			if len(loaded.Bundles) != 1 || loaded.Bundles[0].Name != "bundle-1" || loaded.PersistGeneration != 4 {
				t.Fatalf("bundles=%+v generation=%d", loaded.Bundles, loaded.PersistGeneration)
			}
		})
	}
}
