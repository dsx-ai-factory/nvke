// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package teardown removes what a run.sh bootstrap e2e run creates on the host:
// the fake node containers, the kept bootstrap Kind cluster, the host network
// state the two bridges need, nico-sim and the workers it started, the BGP
// speaker, and the run's scratch files.
//
// It replaces the shell `defer`/EXIT-trap machinery in run.sh. run-nico.sh
// keeps its own copy and is not covered: the resources it names are its own,
// and no Config field holds them. Two differences from that machinery matter:
//
// Steps are declarative, not registered. The shell registered a step only once
// its resource existed, so a run killed before the registration leaked that
// resource with nothing left to clean it. Every step here instead describes
// what the run owns and removes it if present, which makes the plan idempotent
// and lets it run against a host left dirty by a crashed run.
//
// Whether the run is torn down at all is injected, not decided here. A plan
// built with WithTeardown(false) reports what it would remove and removes
// nothing, which keeps a finished cluster — and the kubeconfig that reaches
// it — available to inspect.
package teardown

import (
	"context"
	"errors"
	"fmt"

	"github.com/dsx-ai-factory/nvke/cli/e2e/bootstrap/substrate"
)

// Logf reports progress. It matches substrate.Logf so one logger serves both.
type Logf = substrate.Logf

// Step is one idempotent cleanup action. Run reports what it could not remove;
// a resource that was never created is not an error.
type Step struct {
	// Name identifies the step in logs and in Plan.Steps.
	Name string
	// Run removes the resource. It must succeed when there is nothing to remove.
	Run func(ctx context.Context, log Logf) error
}

// Builder composes a teardown Plan. The zero value is not useful; call New.
//
// Steps are added in the order they run, which is the reverse of the order the
// run creates them: the shell registered them as resources appeared and the
// EXIT trap walked the list backwards.
type Builder struct {
	cfg      Config
	steps    []Step
	teardown bool
	log      Logf
}

// New returns a Builder for cfg with teardown enabled and logging discarded.
func New(cfg Config) *Builder {
	return &Builder{cfg: cfg, teardown: true, log: func(string, ...any) {}}
}

// WithTeardown decides whether the plan removes anything. False keeps the run's
// containers, clusters, network state and scratch files for inspection.
func (b *Builder) WithTeardown(on bool) *Builder {
	b.teardown = on
	return b
}

// WithLogger sends step progress to log.
func (b *Builder) WithLogger(log Logf) *Builder {
	if log != nil {
		b.log = log
	}
	return b
}

// WithStep appends a caller-supplied step, for a stage this package does not
// own yet. It runs after every step added before it.
func (b *Builder) WithStep(step Step) *Builder {
	b.steps = append(b.steps, step)
	return b
}

// WithDefaults adds the steps that undo a run.sh run, in the order the EXIT
// trap ran them: nico-sim and its workers, the host network state, the
// bootstrap cluster, the BGP speaker, the node containers, then the scratch
// paths. Steps whose configuration is empty are skipped.
func (b *Builder) WithDefaults() *Builder {
	cfg := b.cfg
	b.maybe(cfg.SimPIDFile != "", stopSimProcess(cfg.SimPIDFile))
	b.maybe(cfg.SimLabel != "", removeLabelledContainers(cfg.SimLabel))
	b.maybe(cfg.Network != "" && cfg.SpireVIP != "", removeSpireVIP(cfg.Network, cfg.SpireVIP))
	b.maybe(cfg.Network != "", removeForwardRules(cfg.Network))
	b.maybe(cfg.BootstrapCluster != "", deleteKindCluster(cfg.BootstrapCluster))
	b.maybe(cfg.BGPContainer != "", removeContainer(cfg.BGPContainer, cfg.ControlPlaneVIP))
	b.maybe(true, stopSubstrate(cfg.Substrate))
	b.maybe(len(cfg.ScratchFiles)+len(cfg.ScratchDirs) > 0, removeScratch(cfg.ScratchFiles, cfg.ScratchDirs))
	return b
}

func (b *Builder) maybe(when bool, step Step) {
	if when {
		b.steps = append(b.steps, step)
	}
}

// Build freezes the Builder into a Plan.
func (b *Builder) Build() *Plan {
	steps := make([]Step, len(b.steps))
	copy(steps, b.steps)
	return &Plan{steps: steps, teardown: b.teardown, log: b.log}
}

// Plan is a built, immutable sequence of cleanup steps.
type Plan struct {
	steps    []Step
	teardown bool
	log      Logf
}

// Steps names the plan's steps, in the order Run executes them.
func (p *Plan) Steps() []string {
	names := make([]string, 0, len(p.steps))
	for _, s := range p.steps {
		names = append(names, s.Name)
	}
	return names
}

// Run executes every step, in order, whatever the earlier ones reported: a
// resource this run could not remove must not strand the ones after it. The
// returned error joins what failed, so a caller that cares can report a leak;
// the shell this replaces ignored every teardown failure, and the command in
// cmd/teardown still does.
//
// With teardown disabled Run removes nothing and names the steps it skipped.
// It inspects nothing to do so, so the list is what would have been attempted,
// not what is on the host.
func (p *Plan) Run(ctx context.Context) error {
	if !p.teardown {
		p.log("teardown: disabled — skipping %d step(s), removing nothing", len(p.steps))
		for _, s := range p.steps {
			p.log("teardown:   would remove, if present: %s", s.Name)
		}
		return nil
	}
	var errs []error
	for _, s := range p.steps {
		if err := s.Run(ctx, p.log); err != nil {
			p.log("teardown: %s failed: %v", s.Name, err)
			errs = append(errs, fmt.Errorf("%s: %w", s.Name, err))
		}
	}
	return errors.Join(errs...)
}
