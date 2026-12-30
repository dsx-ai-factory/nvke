// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package teardown

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recorder returns a step that appends its name to got, and the error it should
// report.
func recorder(got *[]string, name string, err error) Step {
	return Step{Name: name, Run: func(context.Context, Logf) error {
		*got = append(*got, name)
		return err
	}}
}

func TestPlanRun(t *testing.T) {
	tests := []struct {
		name     string
		teardown bool
		stepErrs []error
		wantRun  []string
		wantErr  bool
	}{
		{
			name:     "runs every step in order",
			teardown: true,
			stepErrs: []error{nil, nil, nil},
			wantRun:  []string{"a", "b", "c"},
		},
		{
			name:     "a failing step does not strand the ones after it",
			teardown: true,
			stepErrs: []error{errors.New("boom"), nil, nil},
			wantRun:  []string{"a", "b", "c"},
			wantErr:  true,
		},
		{
			name:     "every failure is reported, not just the first",
			teardown: true,
			stepErrs: []error{errors.New("one"), nil, errors.New("two")},
			wantRun:  []string{"a", "b", "c"},
			wantErr:  true,
		},
		{
			name:     "teardown disabled runs nothing",
			teardown: false,
			stepErrs: []error{nil, nil, nil},
			wantRun:  nil,
		},
		{
			name:     "teardown disabled runs nothing even when a step would fail",
			teardown: false,
			stepErrs: []error{errors.New("boom"), nil, nil},
			wantRun:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			names := []string{"a", "b", "c"}
			b := New(Config{}).WithTeardown(tt.teardown)
			for i, n := range names {
				b = b.WithStep(recorder(&got, n, tt.stepErrs[i]))
			}
			plan := b.Build()

			err := plan.Run(context.Background())

			assert.Equal(t, tt.wantRun, got)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, names, plan.Steps(), "Steps names every step whether or not it runs")
		})
	}
}

// TestPlanRunJoinsEveryFailure pins that the error names each failing step, so
// a leak can be told apart from the one beside it.
func TestPlanRunJoinsEveryFailure(t *testing.T) {
	var got []string
	plan := New(Config{}).
		WithStep(recorder(&got, "first", errors.New("one"))).
		WithStep(recorder(&got, "second", errors.New("two"))).
		Build()

	err := plan.Run(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "first: one")
	assert.Contains(t, err.Error(), "second: two")
}

// TestWithDefaultsOrder pins the order against the EXIT trap it replaces. The
// shell registered steps as resources appeared and walked the list backwards,
// so this order is that reversal and changing it changes what a failed run
// leaves behind.
func TestWithDefaultsOrder(t *testing.T) {
	cfg := Config{
		Network:          "nvkectl-e2e-nodes",
		BootstrapCluster: "nvkectl-bootstrap",
		BGPContainer:     "nvkectl-e2e-bgp",
		SimLabel:         "nvidia.com/nico-containers.managed=true",
		SimPIDFile:       "/tmp/nico-sim.pid",
		SpireVIP:         "172.26.0.2",
		ControlPlaneVIP:  "172.26.1.1",
		ScratchFiles:     []string{"/tmp/kubeconfig"},
	}

	plan := New(cfg).WithDefaults().Build()

	assert.Equal(t, []string{
		"nico-sim process",
		"nico-sim worker containers",
		"SPIRE VIP address",
		"forward rules",
		"bootstrap kind cluster",
		"BGP speaker nvkectl-e2e-bgp",
		"fake node containers",
		"scratch files",
	}, plan.Steps())
}

// TestWithDefaultsSkipsUnconfigured covers the stages a run never reached: a
// suite that stopped before nico-sim has no PID file and no VIP, and must not
// build steps that would act on another run's resources.
func TestWithDefaultsSkipsUnconfigured(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		absent  string
		present string
	}{
		{
			name:    "no nico-sim PID file means no process step",
			cfg:     Config{Network: "n", SimLabel: "l"},
			absent:  "nico-sim process",
			present: "nico-sim worker containers",
		},
		{
			name:    "no SPIRE VIP means no address step",
			cfg:     Config{Network: "n", BootstrapCluster: "c"},
			absent:  "SPIRE VIP address",
			present: "forward rules",
		},
		{
			name:    "no network means no bridge steps",
			cfg:     Config{BootstrapCluster: "c"},
			absent:  "forward rules",
			present: "bootstrap kind cluster",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			steps := New(tt.cfg).WithDefaults().Build().Steps()
			assert.NotContains(t, steps, tt.absent)
			assert.Contains(t, steps, tt.present)
			assert.Contains(t, steps, "fake node containers", "node teardown is unconditional")
		})
	}
}

func TestRemoveScratch(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "kubeconfig")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o600))
	sub := filepath.Join(dir, "state")
	require.NoError(t, os.MkdirAll(filepath.Join(sub, "nested"), 0o755))

	step := removeScratch([]string{file, filepath.Join(dir, "never-existed")}, []string{sub})
	require.NoError(t, step.Run(context.Background(), func(string, ...any) {}))

	assert.NoFileExists(t, file)
	assert.NoDirExists(t, sub)

	// Idempotent: a second run over the same paths is not an error.
	require.NoError(t, step.Run(context.Background(), func(string, ...any) {}))
}

func TestStopSimProcess(t *testing.T) {
	tests := []struct {
		name    string
		content string
		write   bool
	}{
		{name: "missing PID file is not an error", write: false},
		{name: "empty PID file is not an error", content: "", write: true},
		{name: "unparsable PID file is not an error", content: "not-a-pid", write: true},
		{name: "zero PID is not an error", content: "0", write: true},
		{name: "PID of a process that is gone is not an error", content: "4194303", write: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nico-sim.pid")
			if tt.write {
				require.NoError(t, os.WriteFile(path, []byte(tt.content), 0o600))
			}
			err := stopSimProcess(path).Run(context.Background(), func(string, ...any) {})
			assert.NoError(t, err)
		})
	}
}

func TestConfigWithScratch(t *testing.T) {
	cfg := Config{}.WithScratch([]string{"/a", "", "  ", "/b"}, []string{"/d", ""})

	assert.Equal(t, []string{"/a", "/b"}, cfg.ScratchFiles, "blank entries are dropped")
	assert.Equal(t, []string{"/d"}, cfg.ScratchDirs)
}

// TestDefaultConfigControlPlaneVIP covers run.sh's ${VAR-default} form: an
// explicitly empty value means the run uses no VIP, which is not the same as
// the variable being unset.
func TestDefaultConfigControlPlaneVIP(t *testing.T) {
	t.Run("unset falls back to the default", func(t *testing.T) {
		t.Setenv("NVKECTL_E2E_CONTROL_PLANE_VIP", "x")
		require.NoError(t, os.Unsetenv("NVKECTL_E2E_CONTROL_PLANE_VIP"))
		assert.Equal(t, "172.26.1.1", DefaultConfig().ControlPlaneVIP)
	})
	t.Run("explicitly empty means no VIP", func(t *testing.T) {
		t.Setenv("NVKECTL_E2E_CONTROL_PLANE_VIP", "")
		assert.Empty(t, DefaultConfig().ControlPlaneVIP)
	})
	t.Run("set is honoured", func(t *testing.T) {
		t.Setenv("NVKECTL_E2E_CONTROL_PLANE_VIP", "10.0.0.1")
		assert.Equal(t, "10.0.0.1", DefaultConfig().ControlPlaneVIP)
	})
}

// TestForwardAcceptRules covers the matching that decides which FORWARD rules
// teardown deletes. The dead-bridge case is the one that matters: the shell
// deleted by both ends, so a rule whose other end named a since-recreated
// network could never be matched and survived every run.
func TestForwardAcceptRules(t *testing.T) {
	const node = "br-nodenet00000"

	tests := []struct {
		name  string
		rules string
		want  [][]string
	}{
		{
			name:  "the cross-bridge pair, both directions",
			rules: "-A FORWARD -i br-kind00000000 -o " + node + " -j ACCEPT\n-A FORWARD -i " + node + " -o br-kind00000000 -j ACCEPT",
			want: [][]string{
				{"-i", "br-kind00000000", "-o", node, "-j", "ACCEPT"},
				{"-i", node, "-o", "br-kind00000000", "-j", "ACCEPT"},
			},
		},
		{
			name:  "the same-bridge VIP rule",
			rules: "-A FORWARD -i " + node + " -o " + node + " -j ACCEPT",
			want:  [][]string{{"-i", node, "-o", node, "-j", "ACCEPT"}},
		},
		{
			name:  "a rule whose other end is a bridge that no longer exists",
			rules: "-A FORWARD -i br-deadbridge00 -o " + node + " -j ACCEPT",
			want:  [][]string{{"-i", "br-deadbridge00", "-o", node, "-j", "ACCEPT"}},
		},
		{
			name:  "a rule naming another network is left alone",
			rules: "-A FORWARD -i br-other0000000 -o br-elsewhere000 -j ACCEPT",
			want:  nil,
		},
		{
			name:  "a jump to a CNI chain is left alone",
			rules: "-A FORWARD -i " + node + " -j CNI-FORWARD",
			want:  nil,
		},
		{
			name:  "a rule carrying a match is left alone",
			rules: "-A FORWARD -i " + node + " -o br-kind00000000 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT",
			want:  nil,
		},
		{
			name:  "a DROP is left alone",
			rules: "-A FORWARD -i " + node + " -o br-kind00000000 -j DROP",
			want:  nil,
		},
		{
			name:  "the chain policy line is not a rule",
			rules: "-P FORWARD DROP",
			want:  nil,
		},
		{
			name:  "a rule on another chain is left alone",
			rules: "-A DOCKER-USER -i " + node + " -o br-kind00000000 -j ACCEPT",
			want:  nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, forwardAcceptRules(tt.rules, node))
		})
	}
}

// TestDefaultConfigRemovesTheBootstrapLog pins the path whose staleness breaks
// the next run: run.sh greps the bootstrap log to decide its cluster is up, so
// one left behind makes the next run attach to a cluster that does not exist.
func TestDefaultConfigRemovesTheBootstrapLog(t *testing.T) {
	cfg := DefaultConfig()

	assert.Contains(t, cfg.ScratchFiles, "e2e/bootstrap/.bootstrap.log")
	assert.Contains(t, cfg.ScratchFiles, "e2e/bootstrap/.bootstrap-known-secrets.json",
		"generated credentials must not outlive a kept run either")
	assert.Contains(t, plan(cfg).Steps(), "scratch files")
}

// TestWithScratchKeepsTheSuiteDefaults covers a run adding its own temporary
// paths: the fixed ones still go.
func TestWithScratchKeepsTheSuiteDefaults(t *testing.T) {
	cfg := DefaultConfig().WithScratch([]string{"/tmp/run-specific"}, []string{"/tmp/run-dir"})

	assert.Contains(t, cfg.ScratchFiles, "e2e/bootstrap/.bootstrap.log")
	assert.Contains(t, cfg.ScratchFiles, "/tmp/run-specific")
	assert.Contains(t, cfg.ScratchDirs, "/tmp/run-dir")
}

func plan(cfg Config) *Plan { return New(cfg).WithDefaults().Build() }
