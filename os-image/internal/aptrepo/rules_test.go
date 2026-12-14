// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package aptrepo_test

import (
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo"
	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo/aptrepotest"
)

// ruleSuite is the suite every rule case builds.
var ruleSuite = aptrepo.Suite{
	Codename:      "nvke-test",
	Architectures: []string{"amd64", "arm64"},
	Components:    []string{"main", "kubernetes"},
}

// errRuleSign is what the failing signer returns.
var errRuleSign = errors.New("nvke-test signer refused")

// debSpec names a deb by its control fields. Within a case, one spec is one
// Deb: the deb maker is called once per spec.
type debSpec struct{ pkg, version, arch string }

// String is how a list function names the deb: package_version_architecture.
func (s debSpec) String() string { return s.pkg + "_" + s.version + "_" + s.arch }

var (
	agentAMD64   = debSpec{"nvke-test-agent", "1.0", "amd64"}
	agentARM64   = debSpec{"nvke-test-agent", "1.0", "arm64"}
	agentV2      = debSpec{"nvke-test-agent", "2.0", "amd64"}
	toolsARM64   = debSpec{"nvke-test-tools", "1.0", "arm64"}
	scriptsAll   = debSpec{"nvke-test-scripts", "1.0", "all"}
	scriptsAMD64 = debSpec{"nvke-test-scripts", "2.0", "amd64"}
	kubeletAMD   = debSpec{"nvke-test-kubelet", "1.0", "amd64"}
	riscvOnly    = debSpec{"nvke-test-riscv", "1.0", "riscv64"}
)

// unknownComp is a component ruleSuite does not have.
const unknownComp = "nvke-test-unknown"

// outcome is what one Add or Publish must return.
type outcome int

const (
	succeeds    outcome = iota
	inputError          // wraps aptrepo.ErrInvalidInput
	otherError          // does not wrap aptrepo.ErrInvalidInput
	signerError         // wraps errRuleSign and not aptrepo.ErrInvalidInput
)

// ruleOp is one Add, or one Publish when publish is set.
type ruleOp struct {
	publish   bool
	component string
	debs      []debSpec
	want      outcome
	// wantPaths are the debs whose Paths the error must name.
	wantPaths []debSpec
}

func addOp(component string, want outcome, debs ...debSpec) ruleOp {
	return ruleOp{component: component, debs: debs, want: want}
}

func publishOp(want outcome) ruleOp { return ruleOp{publish: true, want: want} }

// engineRules is the table of aptrepo.Engine's rules. Every implementation
// runs it through runEngineRules unchanged.
var engineRules = []struct {
	name    string
	signErr error
	ops     []ruleOp
	// wantSigned is how many times Publish called Sign.
	wantSigned int
	// wantListed is what each component holds after the case's successful
	// Publish; nil when no Publish succeeds.
	wantListed map[string][]debSpec
}{
	{
		name: "valid adds to both components then publish",
		ops: []ruleOp{
			addOp("main", succeeds, agentAMD64, toolsARM64),
			addOp("kubernetes", succeeds, kubeletAMD),
			publishOp(succeeds),
		},
		wantSigned: 1,
		wantListed: map[string][]debSpec{"main": {agentAMD64, toolsARM64}, "kubernetes": {kubeletAMD}},
	},
	{
		name:       "unknown component",
		ops:        []ruleOp{addOp(unknownComp, inputError, agentAMD64), publishOp(succeeds)},
		wantSigned: 1,
		wantListed: map[string][]debSpec{},
	},
	{
		name:       "wrong architecture",
		ops:        []ruleOp{addOp("main", inputError, riscvOnly), publishOp(succeeds)},
		wantSigned: 1,
		wantListed: map[string][]debSpec{},
	},
	{
		name:       "architecture all accepted",
		ops:        []ruleOp{addOp("main", succeeds, scriptsAll), publishOp(succeeds)},
		wantSigned: 1,
		wantListed: map[string][]debSpec{"main": {scriptsAll}},
	},
	{
		name:       "one package for two architectures in one call",
		ops:        []ruleOp{addOp("main", succeeds, agentAMD64, agentARM64), publishOp(succeeds)},
		wantSigned: 1,
		wantListed: map[string][]debSpec{"main": {agentAMD64, agentARM64}},
	},
	{
		name: "one package for two architectures across calls",
		ops: []ruleOp{
			addOp("main", succeeds, agentARM64),
			addOp("main", succeeds, agentAMD64),
			publishOp(succeeds),
		},
		wantSigned: 1,
		wantListed: map[string][]debSpec{"main": {agentAMD64, agentARM64}},
	},
	{
		name: "duplicate package within one call",
		ops: []ruleOp{
			{component: "main", debs: []debSpec{agentAMD64, agentV2}, want: inputError, wantPaths: []debSpec{agentAMD64, agentV2}},
			publishOp(succeeds),
		},
		wantSigned: 1,
		wantListed: map[string][]debSpec{},
	},
	{
		name: "duplicate package across calls keeps the first",
		ops: []ruleOp{
			addOp("main", succeeds, agentAMD64),
			{component: "main", debs: []debSpec{agentV2}, want: inputError, wantPaths: []debSpec{agentAMD64, agentV2}},
			publishOp(succeeds),
		},
		wantSigned: 1,
		wantListed: map[string][]debSpec{"main": {agentAMD64}},
	},
	{
		name: "architecture all and an architecture within one call",
		ops: []ruleOp{
			{component: "main", debs: []debSpec{scriptsAll, scriptsAMD64}, want: inputError, wantPaths: []debSpec{scriptsAll, scriptsAMD64}},
			publishOp(succeeds),
		},
		wantSigned: 1,
		wantListed: map[string][]debSpec{},
	},
	{
		name: "an architecture after architecture all keeps the first",
		ops: []ruleOp{
			addOp("main", succeeds, scriptsAll),
			{component: "main", debs: []debSpec{scriptsAMD64}, want: inputError, wantPaths: []debSpec{scriptsAll, scriptsAMD64}},
			publishOp(succeeds),
		},
		wantSigned: 1,
		wantListed: map[string][]debSpec{"main": {scriptsAll}},
	},
	{
		name: "architecture all after an architecture keeps the first",
		ops: []ruleOp{
			addOp("main", succeeds, scriptsAMD64),
			{component: "main", debs: []debSpec{scriptsAll}, want: inputError, wantPaths: []debSpec{scriptsAMD64, scriptsAll}},
			publishOp(succeeds),
		},
		wantSigned: 1,
		wantListed: map[string][]debSpec{"main": {scriptsAMD64}},
	},
	{
		name: "same deb in both components",
		ops: []ruleOp{
			addOp("main", succeeds, agentAMD64),
			addOp("kubernetes", succeeds, agentAMD64),
			publishOp(succeeds),
		},
		wantSigned: 1,
		wantListed: map[string][]debSpec{"main": {agentAMD64}, "kubernetes": {agentAMD64}},
	},
	{
		name:       "valid deb before an invalid one adds neither",
		ops:        []ruleOp{addOp("main", inputError, agentAMD64, riscvOnly), publishOp(succeeds)},
		wantSigned: 1,
		wantListed: map[string][]debSpec{},
	},
	{
		name: "component with no debs lists nothing",
		ops: []ruleOp{
			addOp("main", succeeds),
			addOp("kubernetes", succeeds, kubeletAMD),
			publishOp(succeeds),
		},
		wantSigned: 1,
		wantListed: map[string][]debSpec{"kubernetes": {kubeletAMD}},
	},
	{
		name:       "no debs to an unknown component",
		ops:        []ruleOp{addOp(unknownComp, inputError), publishOp(succeeds)},
		wantSigned: 1,
		wantListed: map[string][]debSpec{},
	},
	{
		name: "add after publish is not an input error",
		ops: []ruleOp{
			addOp("main", succeeds, agentAMD64),
			publishOp(succeeds),
			addOp("main", otherError, toolsARM64),
			addOp(unknownComp, otherError, riscvOnly),
		},
		wantSigned: 1,
		wantListed: map[string][]debSpec{"main": {agentAMD64}},
	},
	{
		name: "publish twice",
		ops: []ruleOp{
			addOp("main", succeeds, agentAMD64),
			publishOp(succeeds),
			publishOp(otherError),
		},
		wantSigned: 1,
		wantListed: map[string][]debSpec{"main": {agentAMD64}},
	},
	{
		name:    "failing signer uses up the engine",
		signErr: errRuleSign,
		ops: []ruleOp{
			addOp("main", succeeds, agentAMD64),
			publishOp(signerError),
			publishOp(otherError),
			addOp("main", otherError, toolsARM64),
		},
		wantSigned: 1,
	},
	{
		name:       "publish signs exactly one release body",
		ops:        []ruleOp{addOp("kubernetes", succeeds, kubeletAMD), publishOp(succeeds)},
		wantSigned: 1,
		wantListed: map[string][]debSpec{"kubernetes": {kubeletAMD}},
	},
}

// runEngineRules runs engineRules against one aptrepo.Engine implementation.
// newEngine returns a fresh engine for a suite. newDeb returns a deb with the
// given control fields: placeholder Paths for a fake, real files for a real
// engine. list returns, after a successful Publish, the debs each component of
// e holds, each once, named as debSpec.String names them.
func runEngineRules(
	t *testing.T,
	newEngine func(t *testing.T, suite aptrepo.Suite) aptrepo.Engine,
	newDeb func(t *testing.T, pkg, version, arch string) aptrepo.Deb,
	list func(t *testing.T, e aptrepo.Engine) map[string][]string,
) {
	t.Helper()
	for _, tc := range engineRules {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			engine := newEngine(t, ruleSuite)
			signer := &aptrepotest.Signer{Key: []byte("nvke-test-key-marker"), SignErr: tc.signErr}

			debs := map[debSpec]aptrepo.Deb{}
			deb := func(s debSpec) aptrepo.Deb {
				d, ok := debs[s]
				if !ok {
					d = newDeb(t, s.pkg, s.version, s.arch)
					debs[s] = d
				}
				return d
			}

			for i, op := range tc.ops {
				var err error
				var what string
				if op.publish {
					what = fmt.Sprintf("op %d: Publish", i)
					err = engine.Publish(ctx, signer)
				} else {
					what = fmt.Sprintf("op %d: Add to %s", i, op.component)
					args := make([]aptrepo.Deb, 0, len(op.debs))
					for _, s := range op.debs {
						args = append(args, deb(s))
					}
					err = engine.Add(ctx, op.component, args...)
				}

				switch op.want {
				case succeeds:
					require.NoError(t, err, what)
				case inputError:
					require.ErrorIs(t, err, aptrepo.ErrInvalidInput, what)
				case otherError:
					require.Error(t, err, what)
					assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput, what)
				case signerError:
					require.ErrorIs(t, err, errRuleSign, what)
					assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput, what)
				}
				for _, s := range op.wantPaths {
					assert.Contains(t, err.Error(), deb(s).Path, what)
				}
			}

			require.Len(t, signer.Signed, tc.wantSigned, "Sign calls")
			for _, body := range signer.Signed {
				assert.Contains(t, string(body), "Codename: nvke-test\n", "the signed Release body")
			}
			if tc.wantListed == nil {
				return
			}
			got := list(t, engine)
			for _, c := range ruleSuite.Components {
				var want []string
				for _, s := range tc.wantListed[c] {
					want = append(want, s.String())
				}
				assert.ElementsMatch(t, want, got[c], "component %s", c)
			}
		})
	}
}

func TestEngineRulesFake(t *testing.T) {
	runEngineRules(t,
		func(_ *testing.T, suite aptrepo.Suite) aptrepo.Engine { return aptrepotest.NewEngine(suite) },
		func(_ *testing.T, pkg, version, arch string) aptrepo.Deb {
			return aptrepo.Deb{
				Path:         filepath.Join("placeholder", pkg+"_"+version+"_"+arch+".deb"),
				Package:      pkg,
				Version:      version,
				Architecture: arch,
			}
		},
		func(t *testing.T, e aptrepo.Engine) map[string][]string {
			fake, ok := e.(*aptrepotest.Engine)
			require.True(t, ok)
			require.True(t, fake.Published, "list runs after a successful Publish")
			listed := map[string][]string{}
			for c, debs := range fake.Added {
				for _, d := range debs {
					listed[c] = append(listed[c], debSpec{d.Package, d.Version, d.Architecture}.String())
				}
			}
			return listed
		},
	)
}
