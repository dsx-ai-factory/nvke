// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package qualification

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestScopeMatches(t *testing.T) {
	stream := StreamDefinition{
		Name:         "nico-amd64-kube-1.34",
		Capabilities: map[string]string{"provider": "nico", "arch": "amd64", "kube": "1.34"},
	}

	for _, tc := range []struct {
		name     string
		selector map[string]string
		want     bool
	}{
		{"no selector matches everything", nil, true},
		{"one capability", map[string]string{"kube": "1.34"}, true},
		{"every capability", map[string]string{"provider": "nico", "arch": "amd64", "kube": "1.34"}, true},
		{"wrong value", map[string]string{"kube": "1.35"}, false},
		{"one of two wrong", map[string]string{"kube": "1.34", "arch": "arm64"}, false},
		{"capability the stream lacks", map[string]string{"gpu": "gb200"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := (Scope{Selector: tc.selector}).Matches(stream); got != tc.want {
				t.Errorf("Matches() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestScopeMatchesANamedStream checks that a stream the scope names is matched
// where its selector would leave it out, and that naming one widens nothing else.
func TestScopeMatchesANamedStream(t *testing.T) {
	scope := Scope{Selector: map[string]string{"gpu": "gb200"}, Streams: []string{"gb300"}}
	if !scope.Matches(StreamDefinition{Name: "gb300", Capabilities: map[string]string{"gpu": "gb300"}}) {
		t.Error("a named stream should be matched")
	}
	if scope.Matches(StreamDefinition{Name: "l40s", Capabilities: map[string]string{"gpu": "l40s"}}) {
		t.Error("a stream neither named nor selected should not be matched")
	}
}

// TestScopeNamingStreamsWithoutASelector checks that a scope with names and
// no selector covers only the names, not every stream as an empty selector
// otherwise would, and that a named stream wins over Exclude.
func TestScopeNamingStreamsWithoutASelector(t *testing.T) {
	gb300 := StreamDefinition{Name: "gb300", Capabilities: map[string]string{"gpu": "gb300"}}
	l40s := StreamDefinition{Name: "l40s", Capabilities: map[string]string{"gpu": "l40s"}}

	named := Scope{Streams: []string{"gb300"}}
	if !named.Matches(gb300) {
		t.Error("the named stream should be matched")
	}
	if named.Matches(l40s) {
		t.Error("a scope with names and no selector should cover only the names")
	}
	if !(Scope{Exclude: map[string]string{"gpu": "gb300"}, Streams: []string{"gb300"}}).Matches(gb300) {
		t.Error("a named stream should be matched even where Exclude would take it back")
	}
}

// TestScopeExcludes checks that a scope leaves out the streams carrying a
// capability it excludes, with a selector or without one.
func TestScopeExcludes(t *testing.T) {
	forge := StreamDefinition{Name: "forge", Capabilities: map[string]string{"provider": "forge"}}
	perf := StreamDefinition{Name: "perf", Capabilities: map[string]string{"provider": "forge", "profile": "perf"}}

	scope := Scope{Selector: map[string]string{"provider": "forge"}, Exclude: map[string]string{"profile": "perf"}}
	if !scope.Matches(forge) {
		t.Error("a stream without the excluded capability should be matched")
	}
	if scope.Matches(perf) {
		t.Error("a stream with the excluded capability should be left out")
	}
	if (Scope{Exclude: map[string]string{"profile": "perf"}}).Matches(perf) {
		t.Error("a scope with no selector still leaves out what it excludes")
	}
	if !(Scope{Exclude: map[string]string{"profile": "other"}}).Matches(perf) {
		t.Error("a different value of the excluded capability should not leave the stream out")
	}
}

const validPolicy = `
apiVersion: nvke.nvidia.com/v1alpha1
kind: QualificationPolicy
spec:
  scopes:
    full: {}
  streams:
    - name: a
      capabilities: {kube: "1.34"}
`

// TestLoadPolicyRejects checks that a policy with a structural, selector,
// exclude or parameter fault is refused with an error that names it.
func TestLoadPolicyRejects(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"wrong apiVersion", strings.Replace(validPolicy, "v1alpha1", "v1", 1), "apiVersion"},
		{"wrong kind", strings.Replace(validPolicy, "QualificationPolicy", "Widget", 1), "kind"},
		{"unknown field", strings.Replace(validPolicy, "  scopes:", "  scopez:", 1), "unknown field"},
		{
			"components no longer belong in the policy",
			strings.Replace(validPolicy, "  scopes:", "  components: [controller]\n  scopes:", 1),
			"unknown field",
		},
		{
			"selector on a capability no stream declares",
			strings.Replace(validPolicy, "full: {}", `full: {selector: {gpu: gb200}}`, 1),
			"which no stream declares",
		},
		{
			"duplicate stream name",
			validPolicy + "    - name: a\n      capabilities: {kube: \"1.35\"}\n",
			"two streams are named",
		},
		{
			"stream with no capabilities",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {}", 1),
			"no capabilities",
		},
		{
			"no streams",
			strings.Replace(validPolicy, "  streams:\n    - name: a\n      capabilities: {kube: \"1.34\"}\n", "  streams: []\n", 1),
			"spec.streams is empty",
		},
		{
			"exclude on a capability no stream declares",
			strings.Replace(validPolicy, "full: {}", `full: {exclude: {gpu: gb200}}`, 1),
			"excludes capability",
		},
		{
			"exclude with no value",
			strings.Replace(validPolicy, "full: {}", `full: {exclude: {kube: ""}}`, 1),
			"with no value",
		},
		{
			"a parameter nothing reads",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {tenantWorker: 3}", 1),
			"unknown field",
		},
		{
			"a negative tenant worker count",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {tenantWorkers: -1}", 1),
			"tenantWorkers is -1",
		},
		{
			"a negative monitoring worker count",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {monitoringWorkers: -1}", 1),
			"monitoringWorkers is -1",
		},
		{
			"a negative tenant control plane count",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {tenantControlPlaneNodes: -1}", 1),
			"tenantControlPlaneNodes is -1",
		},
		{
			"a min worker ready percent above 100",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {minWorkerReadyPercent: 101}", 1),
			"minWorkerReadyPercent is 101",
		},
		{
			"a negative min worker ready percent",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {minWorkerReadyPercent: -5}", 1),
			"minWorkerReadyPercent is -5",
		},
		{
			"a negative worker readiness grace window",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {workerReadinessGraceMinutes: -1}", 1),
			"workerReadinessGraceMinutes is -1",
		},
		{
			"a negative node provisioning timeout",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {nodeProvisioningTimeoutMinutes: -1}", 1),
			"nodeProvisioningTimeoutMinutes is -1",
		},
		{
			"a negative tenant terminating timeout",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {tenantTerminatingTimeoutMinutes: -1}", 1),
			"tenantTerminatingTimeoutMinutes is -1",
		},
		{
			"a negative early replacement",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {earlyReplaceAfterMinutes: -1, nodeProvisioningTimeoutMinutes: 50}", 1),
			"earlyReplaceAfterMinutes is -1",
		},
		{
			"an early replacement no shorter than the node provisioning timeout",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {earlyReplaceAfterMinutes: 50, nodeProvisioningTimeoutMinutes: 50}", 1),
			"earlyReplaceAfterMinutes is 50",
		},
		{
			"an early replacement without a node provisioning timeout",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {earlyReplaceAfterMinutes: 30}", 1),
			"earlyReplaceAfterMinutes is 30",
		},
		{
			"a negative worker terminating timeout",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {workerTerminatingTimeoutMinutes: -1}", 1),
			"workerTerminatingTimeoutMinutes is -1",
		},
		{
			"a negative suite timeout",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {suiteTimeoutMinutes: -5}", 1),
			"suiteTimeoutMinutes is -5",
		},
		{
			"an environment that is a path",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {environment: ../forge}", 1),
			"not an environment file's name",
		},
		{
			"a TestGrid group that is a path",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {testGridGroup: nvke/perf}", 1),
			"not a TestGrid group's name",
		},
		{
			"a TestGrid group with uppercase letters",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {testGridGroup: NVKE-perf}", 1),
			"not a TestGrid group's name",
		},
		{
			"a kaps-bench recipe outside the recipes root",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {kapsBenchRecipes: [../cluster-density-v2]}", 1),
			`kapsBenchRecipes entry "../cluster-density-v2" is not a path inside the recipes root without a comma`,
		},
		{
			"a kaps-bench recipe carrying a comma",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {kapsBenchRecipes: [\"a,b.yaml\"]}", 1),
			`kapsBenchRecipes entry "a,b.yaml"`,
		},
		{
			"an empty kaps-bench recipe list",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {kapsBenchRecipes: []}", 1),
			"kapsBenchRecipes is empty",
		},
		{
			"an empty kaps-bench recipe",
			strings.Replace(validPolicy, `      capabilities: {kube: "1.34"}`, "      capabilities: {kube: \"1.34\"}\n      parameters: {kapsBenchRecipes: [\"\"]}", 1),
			`kapsBenchRecipes entry ""`,
		},
		{"no scopes", strings.Replace(validPolicy, "    full: {}\n", "", 1), "spec.scopes is empty"},
		{
			"a named stream the policy does not declare",
			strings.Replace(validPolicy, "full: {}", "full: {streams: [missing]}", 1),
			`names stream "missing", which the policy does not declare`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadPolicy(write(t, "policy.yaml", tc.body))
			wantError(t, err, tc.want)
		})
	}
}

func TestLoadPolicyAccepts(t *testing.T) {
	p, err := LoadPolicy(write(t, "policy.yaml", `
apiVersion: nvke.nvidia.com/v1alpha1
kind: QualificationPolicy
metadata: {name: nvke}
spec:
  scopes:
    active: {selector: {kube: "1.34"}}
    full: {}
  streams:
    - name: a
      capabilities: {kube: "1.34", arch: amd64}
    - name: b
      capabilities: {kube: "1.35", arch: amd64}
`))
	if err != nil {
		t.Fatal(err)
	}

	if got := len(p.Spec.Streams); got != 2 {
		t.Errorf("got %d streams, want 2", got)
	}
	if p.Spec.Scopes["full"].Selector != nil {
		t.Error("the full scope should carry no selector")
	}
	if got := p.Spec.Scopes["active"].Selector["kube"]; got != "1.34" {
		t.Errorf("active selects kube %q, want 1.34", got)
	}
}

// TestLoadPolicyAcceptsParametersAndExcludes checks that a policy whose scopes
// exclude and whose streams carry parameters loads with both intact.
func TestLoadPolicyAcceptsParametersAndExcludes(t *testing.T) {
	p, err := LoadPolicy(write(t, "policy.yaml", `
apiVersion: nvke.nvidia.com/v1alpha1
kind: QualificationPolicy
spec:
  scopes:
    full: {selector: {provider: forge}, exclude: {profile: perf}}
    perf: {selector: {profile: perf}}
  streams:
    - name: a
      capabilities: {provider: forge, kube: "1.34"}
    - name: b
      capabilities: {provider: forge, profile: perf, kube: "1.34"}
      parameters: {environment: forge-perf, tenantWorkers: 3, monitoringWorkers: 1, tenantControlPlaneNodes: 3, minWorkerReadyPercent: 95, workerReadinessGraceMinutes: 15, nodeProvisioningTimeoutMinutes: 40, tenantTerminatingTimeoutMinutes: 120, earlyReplaceAfterMinutes: 20, workerTerminatingTimeoutMinutes: 15, suiteTimeoutMinutes: 215, testGridGroup: nvke-scale, kapsBenchRecipes: [nvke-scale/cluster-density-v2]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Spec.Streams[0].Parameters; !reflect.DeepEqual(got, Parameters{}) {
		t.Errorf("a stream naming no parameters has %+v", got)
	}
	grace15 := 15
	want := Parameters{Environment: "forge-perf", TenantWorkers: 3, MonitoringWorkers: 1, TenantControlPlaneNodes: 3, MinWorkerReadyPercent: 95, WorkerReadinessGraceMinutes: &grace15, NodeProvisioningTimeoutMinutes: 40, TenantTerminatingTimeoutMinutes: 120, SuiteTimeoutMinutes: 215, TestGridGroup: "nvke-scale", KapsBenchRecipes: []string{"nvke-scale/cluster-density-v2"}, EarlyReplaceAfterMinutes: 20, WorkerTerminatingTimeoutMinutes: 15}
	if got := p.Spec.Streams[1].Parameters; !reflect.DeepEqual(got, want) {
		t.Errorf("parameters = %+v, want %+v", got, want)
	}
}

// Perf waits for every worker while the controller replaces stuck
// ones, and takes 95% only in the last 20 minutes of its 140 minute readiness
// wait at 55 nodes: 90 minutes for the nodes plus the 50 minute timeout.
func TestShippedPerfStreamFallsBackOnlyAtTheEnd(t *testing.T) {
	p, err := LoadPolicy("../../policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	perf := 0
	for _, s := range p.Spec.Streams {
		if s.Capabilities["profile"] != "perf" {
			continue
		}
		perf++
		got := s.Parameters
		if got.MinWorkerReadyPercent != 95 || got.WorkerReadinessGraceMinutes == nil || *got.WorkerReadinessGraceMinutes != 120 || got.NodeProvisioningTimeoutMinutes != 50 {
			t.Errorf("%s: minWorkerReadyPercent %d, workerReadinessGraceMinutes %v, nodeProvisioningTimeoutMinutes %d; want 95, 120 and 50",
				s.Name, got.MinWorkerReadyPercent, got.WorkerReadinessGraceMinutes, got.NodeProvisioningTimeoutMinutes)
		}
	}
	if perf == 0 {
		t.Fatal("release/policy.yaml has no perf stream")
	}
}

// TestShippedPolicyReplacesEarlyOnlyOnThePerfStream checks that only the perf stream replaces stuck workers early, after 30 minutes.
func TestShippedPolicyReplacesEarlyOnlyOnThePerfStream(t *testing.T) {
	t.Log("Doing: loading the shipped policy")
	p, err := LoadPolicy("../../policy.yaml")
	if err != nil {
		t.Fatal(err)
	}

	t.Log("Testing: the perf stream sets earlyReplaceAfterMinutes to 30 and no other stream sets it")
	for _, s := range p.Spec.Streams {
		want := 0
		if s.Capabilities["profile"] == "perf" {
			want = 30
		}
		if got := s.Parameters.EarlyReplaceAfterMinutes; got != want {
			t.Errorf("%s sets earlyReplaceAfterMinutes %d, want %d", s.Name, got, want)
		}
	}
}

// TestShippedPolicyReleasesControlPlanesOnlyOnThePerfStream checks that only the perf stream waits 15 minutes for its workers alone.
func TestShippedPolicyReleasesControlPlanesOnlyOnThePerfStream(t *testing.T) {
	t.Log("Doing: loading the shipped policy")
	p, err := LoadPolicy("../../policy.yaml")
	if err != nil {
		t.Fatal(err)
	}

	t.Log("Testing: the perf stream sets workerTerminatingTimeoutMinutes to 15 and no other stream sets it")
	for _, s := range p.Spec.Streams {
		want := 0
		if s.Capabilities["profile"] == "perf" {
			want = 15
		}
		if got := s.Parameters.WorkerTerminatingTimeoutMinutes; got != want {
			t.Errorf("%s sets workerTerminatingTimeoutMinutes %d, want %d", s.Name, got, want)
		}
	}
}

// The perf stream holds the NVKE Scale site for hours, so only the scope that
// names it may select it. A scope added later with no selector would select
// it too, and this is what catches that.
func TestShippedPolicyKeepsThePerfStreamToItsScope(t *testing.T) {
	p, err := LoadPolicy("../../policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const perf = "forge-cpu-amd64-ubuntu-24.04-kube-1.37-perf"
	for name, scope := range p.Spec.Scopes {
		var selected []string
		for _, s := range p.Spec.Streams {
			if scope.Matches(s) {
				selected = append(selected, s.Name)
			}
		}
		if name == "perf" {
			if len(selected) != 1 || selected[0] != perf {
				t.Errorf("scope perf selects %v, want only %s", selected, perf)
			}
			continue
		}
		for _, n := range selected {
			if n == perf {
				t.Errorf("scope %s selects the perf stream", name)
			}
		}
	}
	if _, ok := p.Spec.Scopes["perf"]; !ok {
		t.Error("the policy has no perf scope")
	}
}

// TestShippedPolicyGivesOnlyThePerfStreamItsOwnTestGridGroup checks that the
// perf stream publishes to nvke-scale and every other stream to the subject's group.
func TestShippedPolicyGivesOnlyThePerfStreamItsOwnTestGridGroup(t *testing.T) {
	t.Log("Doing: loading the shipped policy")
	p, err := LoadPolicy("../../policy.yaml")
	if err != nil {
		t.Fatal(err)
	}

	t.Log("Testing: the perf stream names nvke-scale and no other stream names a group")
	for _, s := range p.Spec.Streams {
		want := ""
		if s.Capabilities["profile"] == "perf" {
			want = "nvke-scale"
		}
		if got := s.Parameters.TestGridGroup; got != want {
			t.Errorf("%s names TestGrid group %q, want %q", s.Name, got, want)
		}
	}
}

// TestShippedPolicyGivesOnlyThePerfStreamMonitoringNodes checks that the perf
// stream's tenant gets two monitoring nodes and no other stream's tenant gets one.
func TestShippedPolicyGivesOnlyThePerfStreamMonitoringNodes(t *testing.T) {
	t.Log("Doing: loading the shipped policy")
	p, err := LoadPolicy("../../policy.yaml")
	if err != nil {
		t.Fatal(err)
	}

	t.Log("Testing: the perf stream asks for two monitoring nodes and no other stream asks for any")
	for _, s := range p.Spec.Streams {
		want := 0
		if s.Capabilities["profile"] == "perf" {
			want = 2
		}
		if got := s.Parameters.MonitoringWorkers; got != want {
			t.Errorf("%s asks for %d monitoring workers, want %d", s.Name, got, want)
		}
	}
}

// Each DSX label runs exactly the datahalls it names. A DSX stream added later
// fails here until it is placed in these scopes on purpose.
func TestShippedPolicyKeepsEachDSXScopeToItsStreams(t *testing.T) {
	p, err := LoadPolicy("../../policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	const (
		l40s    = "dsx-l40s-amd64-ubuntu-24.04-kube-1.36"
		vrNVL72 = "dsx-vr-nvl72-arm64-ubuntu-26.04-kube-1.37"
		gb300   = "dsx-gb300-arm64-ubuntu-26.04-kube-1.37"
	)
	for name, want := range map[string][]string{
		"dsx":       {l40s, vrNVL72},
		"dsx-amd64": {l40s},
		"dsx-arm64": {vrNVL72},
		"dsx-gb300": {gb300},
	} {
		scope, ok := p.Spec.Scopes[name]
		if !ok {
			t.Errorf("the policy has no %s scope", name)
			continue
		}
		var selected []string
		for _, s := range p.Spec.Streams {
			if scope.Matches(s) {
				selected = append(selected, s.Name)
			}
		}
		if !slices.Equal(selected, want) {
			t.Errorf("scope %s selects %v, want %v", name, selected, want)
		}
	}
}

// TestShippedPolicyRunsKapsBenchOnThePerfStreamOnly checks that the perf stream
// runs kaps-bench's cluster-density-v2 recipe and that no other stream runs kaps-bench.
func TestShippedPolicyRunsKapsBenchOnThePerfStreamOnly(t *testing.T) {
	t.Log("Doing: loading the shipped policy")
	p, err := LoadPolicy("../../policy.yaml")
	if err != nil {
		t.Fatal(err)
	}

	t.Log("Testing: the perf stream runs nvke-scale/cluster-density-v2 alone, and no other stream runs a recipe")
	for _, s := range p.Spec.Streams {
		var want []string
		if s.Capabilities["profile"] == "perf" {
			want = []string{"nvke-scale/cluster-density-v2"}
		}
		if got := s.Parameters.KapsBenchRecipes; !reflect.DeepEqual(got, want) {
			t.Errorf("%s runs kaps-bench recipes %q, want %q", s.Name, got, want)
		}
	}
}

// kube-1.37 is the scope a run uses to qualify the next minor alone, so it must
// select the six Forge 1.37 streams and nothing else. The perf stream is on 1.37
// too, and only the perf scope selects it.
func TestShippedPolicyKube137ScopeSelectsTheForge137Streams(t *testing.T) {
	p, err := LoadPolicy("../../policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	scope, ok := p.Spec.Scopes["kube-1.37"]
	if !ok {
		t.Fatal("the policy has no kube-1.37 scope")
	}

	t.Log("Testing: kube-1.37 selects exactly the six Forge 1.37 streams")
	var got []string
	for _, s := range p.Spec.Streams {
		if scope.Matches(s) {
			got = append(got, s.Name)
		}
	}
	want := []string{
		"forge-gb200-amd64-ubuntu-24.04-kube-1.37",
		"forge-gb200-arm64-ubuntu-24.04-kube-1.37",
		"forge-gb200-amd64-ubuntu-26.04-kube-1.37",
		"forge-gb200-arm64-ubuntu-26.04-kube-1.37",
		"forge-l40s-amd64-ubuntu-24.04-kube-1.37",
		"forge-l40s-amd64-ubuntu-26.04-kube-1.37",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("kube-1.37 selects %v, want %v", got, want)
	}

	t.Log("Testing: the perf stream is on Kubernetes 1.37")
	for _, s := range p.Spec.Streams {
		if s.Capabilities["profile"] == "perf" && s.Capabilities["kube"] != "1.37" {
			t.Errorf("perf stream %s is on kube %s, want 1.37", s.Name, s.Capabilities["kube"])
		}
	}
}

// A beta tag qualifies golden-path, and rc-promotion.yml cuts a release
// candidate only from a golden-path run that passed, so this list is the gate.
func TestShippedPolicyGoldenPathIsGB200AndGB300(t *testing.T) {
	p, err := LoadPolicy("../../policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var selected []string
	for _, s := range p.Spec.Streams {
		if p.Spec.Scopes["golden-path"].Matches(s) {
			selected = append(selected, s.Name)
		}
	}
	want := []string{
		"forge-gb200-amd64-ubuntu-24.04-kube-1.36",
		"forge-gb200-arm64-ubuntu-24.04-kube-1.36",
		"forge-gb200-amd64-ubuntu-24.04-kube-1.37",
		"forge-gb200-arm64-ubuntu-24.04-kube-1.37",
		"dsx-gb300-arm64-ubuntu-26.04-kube-1.37",
	}
	if !slices.Equal(selected, want) {
		t.Errorf("golden-path selects %v, want %v", selected, want)
	}
}

// Each stream's name must match its capabilities, by the rule in release/policy.yaml.
func TestShippedPolicyNamesEachStreamFromItsCapabilities(t *testing.T) {
	p, err := LoadPolicy("../../policy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range p.Spec.Streams {
		c := s.Capabilities
		parts := []string{c["provider"]}
		if c["gpu"] != "" {
			parts = append(parts, c["gpu"])
		} else if c["machineType"] != "" {
			parts = append(parts, c["machineType"])
		}
		parts = append(parts, c["arch"], "ubuntu", c["ubuntu"], "kube", c["kube"])
		if c["profile"] != "" {
			parts = append(parts, c["profile"])
		}
		if want := strings.Join(parts, "-"); s.Name != want {
			t.Errorf("stream %s declares %v, so its name should be %s", s.Name, c, want)
		}
	}
}
