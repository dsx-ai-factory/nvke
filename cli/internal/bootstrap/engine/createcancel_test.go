// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type cancelCreateRunner struct {
	*fakeRunner
	cancel  context.CancelFunc
	t       *testing.T
	probes  int
	deleted bool
}

func (r *cancelCreateRunner) Run(ctx context.Context, env map[string]string, name string, args ...string) (string, error) {
	switch {
	case name == "kind" && args[0] == "create":
		r.cancel()
		return "", ctx.Err()
	case name == RuntimeCLI:
		r.probes++
		r.recordCleanupContext(ctx)
	case name == "kind" && args[0] == "delete":
		r.deleted = true
		r.recordCleanupContext(ctx)
	}
	return r.fakeRunner.Run(ctx, env, name, args...)
}

func (r *cancelCreateRunner) recordCleanupContext(ctx context.Context) {
	r.t.Helper()
	if err := ctx.Err(); err != nil {
		r.t.Errorf("cleanup used an already canceled context: %v", err)
	}
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > createCleanupTimeout {
		r.t.Error("cleanup context has no bounded deadline")
	}
}

func TestCreate_CleansUpAfterACancelledCreate(t *testing.T) {
	for _, tc := range []struct {
		name string
		keep bool
	}{
		{name: "delete owned seed"},
		{name: "keep owned seed", keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			dir := t.TempDir()
			runner := &cancelCreateRunner{fakeRunner: createFailureRunner(), cancel: cancel, t: t}
			_, err := New(runner, nil).Create(ctx, Config{
				ClusterName:       "test-cluster",
				DiagnosticsDir:    dir,
				KeepFailedCluster: tc.keep,
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("expected an error from a canceled create, got %v", err)
			}
			if runner.probes == 0 {
				t.Fatal("diagnostics were skipped")
			}
			if _, err := os.Stat(filepath.Join(dir, createFailureReport)); err != nil {
				t.Errorf("diagnostics report: %v", err)
			}
			if runner.deleted == tc.keep {
				t.Errorf("deleted = %t with KeepFailedCluster = %t", runner.deleted, tc.keep)
			}
		})
	}
}
