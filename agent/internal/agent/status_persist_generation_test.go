// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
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
			if !assert.NoError(t, err) {
				return
			}
			err = persister.Persist(&NodeStatus{
				PersistGeneration:   2,
				NodeAgentOperations: map[string]NodeAgentOperation{tt.older.ID: tt.older},
			})
			if !assert.NoError(t, err) {
				return
			}
			loaded, err := persister.LoadFromStateFile()
			if !assert.NoError(t, err) {
				return
			}
			assert.Contains(t, loaded.NodeAgentOperations, "op-1")
			assert.Equal(t, tt.want, loaded.NodeAgentOperations["op-1"])
			if !assert.Len(t, loaded.Bundles, 1) {
				return
			}
			assert.Equal(t, "bundle-1", loaded.Bundles[0].Name)
			assert.Equal(t, uint64(4), loaded.PersistGeneration)
		})
	}
}

func TestPersistMovesUnreadableStateAside(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	err := os.WriteFile(path, []byte("{not json"), 0o644)
	if !assert.NoError(t, err) {
		return
	}
	persister := &JSONFilePersister{Path: path}
	err = persister.Persist(&NodeStatus{Status: ReadyStatus, PersistGeneration: 1})
	if !assert.NoError(t, err) {
		return
	}
	loaded, err := persister.LoadFromStateFile()
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, ReadyStatus, loaded.Status)
	assert.Equal(t, uint64(1), loaded.PersistGeneration)
	aside, err := filepath.Glob(path + ".unreadable*")
	if !assert.NoError(t, err) {
		return
	}
	assert.Len(t, aside, 1)
}

func TestPersistLeavesAReadErrorInPlace(t *testing.T) {
	persister := &JSONFilePersister{Path: t.TempDir()}
	err := persister.Persist(&NodeStatus{Status: ReadyStatus, PersistGeneration: 1})
	assert.Error(t, err)
}

func TestFlushStatusUpdatesTheExistingStatusObject(t *testing.T) {
	persister := &JSONFilePersister{Path: filepath.Join(t.TempDir(), "state.json")}
	live := &NodeStatus{PersistGeneration: 3, Status: ReadyStatus}
	server := &NodeAgentServer{Persister: persister, NodeStatus: live}
	server.flushStatus(&NodeStatus{
		PersistGeneration: 4,
		Status:            ErrorStatus,
		ErrorMessage:      "kubeadm init failed",
	})
	assert.Same(t, live, server.NodeStatus)
	live.Status = "reset"
	err := persister.Persist(live)
	if !assert.NoError(t, err) {
		return
	}
	loaded, err := persister.LoadFromStateFile()
	if !assert.NoError(t, err) {
		return
	}
	assert.Equal(t, "reset", loaded.Status)
}

func TestRefreshInstalledPackagesSurvivesAnOlderCompletionWrite(t *testing.T) {
	bin := t.TempDir()
	script := filepath.Join(bin, "dpkg-query")
	body := "#!/bin/sh\nprintf '%s\\n' 'libc6 2.39-0ubuntu8.4 ii'\n"
	err := os.WriteFile(script, []byte(body), 0o755)
	if !assert.NoError(t, err) {
		return
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	persister := &JSONFilePersister{Path: filepath.Join(t.TempDir(), "state.json")}
	server := &NodeAgentServer{
		Persister: persister,
		NodeStatus: &NodeStatus{
			PersistGeneration: 5,
			InstalledPackages: []InstalledDebPackage{{Name: "old"}},
		},
	}
	server.refreshNodeStatusInstalledPackages(context.Background())
	assert.Greater(t, server.NodeStatus.PersistGeneration, uint64(5))

	err = persister.Persist(&NodeStatus{
		PersistGeneration: 5,
		InstalledPackages: []InstalledDebPackage{{Name: "old"}},
		NodeAgentOperations: map[string]NodeAgentOperation{
			"op-1": {ID: "op-1", Type: "test", Phase: NodeAgentOperationPhaseSucceeded, Step: "succeeded"},
		},
	})
	if !assert.NoError(t, err) {
		return
	}
	loaded, err := persister.LoadFromStateFile()
	if !assert.NoError(t, err) {
		return
	}
	if !assert.Len(t, loaded.InstalledPackages, 1) {
		return
	}
	assert.Equal(t, "libc6", loaded.InstalledPackages[0].Name)
	assert.Contains(t, loaded.NodeAgentOperations, "op-1")
	assert.Equal(t, NodeAgentOperationPhaseSucceeded, loaded.NodeAgentOperations["op-1"].Phase)
}
