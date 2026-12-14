// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// These test release/hack/qualify-e2e.sh, the steps the qualification
// workflow and `qualify local` both run. Only the steps that reach nothing
// past git are run here: the ones that pull, build or take a machine are the
// workflow's to prove.
package qualification_test

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	script = "../../hack/qualify-e2e.sh"
	// kapsRecipesRoot is a recipe package pinned the way the kaps-bench-recipes step pins one.
	kapsRecipesRoot = "oci://nvcr.io/j7sbcjl3qgta/kaps-recipes:8175e48dd9f0ca814caa7caf5b28ae0f5fe6a272@sha256:d6d21a3fd3d76f476e4f0f829397974ccf42dea4fe869183466d611f76d81ad5"
)

// shells are the bashes to run the script under: whatever is on PATH, and
// /bin/bash, which on macOS is 3.2 and is what a workstation runs it with.
func shells(t *testing.T) []string {
	t.Helper()
	var out []string
	seen := map[string]bool{}
	for _, name := range []string{"bash", "/bin/bash"} {
		path, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || seen[resolved] {
			continue
		}
		seen[resolved] = true
		out = append(out, path)
	}
	if len(out) == 0 {
		t.Fatal("no bash to run the script with")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not on PATH; the script needs it")
	}
	return out
}

func git(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), "git", args...).Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// plan is the fixture with its commit set to this checkout's HEAD, which is
// a commit the resolve step can find without fetching.
func plan(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/script-plan.json")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(b), "COMMIT", git(t, "rev-parse", "HEAD"))), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// steps runs the script's steps in order with what the earlier ones wrote, as
// the workflow does through $GITHUB_ENV.
type steps struct {
	t     *testing.T
	shell string
	env   map[string]string
	file  string
	// script is a copy of the script to run in place of this checkout's, when set.
	script string
}

func newSteps(t *testing.T, shell string, env map[string]string) *steps {
	t.Helper()
	l := &steps{t: t, shell: shell, file: filepath.Join(t.TempDir(), "steps.env"), env: map[string]string{
		"QUALIFY_E2E_SITE_CONTROLLER_VERSION": "",
		"SITE_STAGE":                          "full",
		"DRY_RUN":                             "true",
		"SITE_IMAGE_REGISTRY":                 "nvcr",
		"QUALIFY_E2E_NGC_ORG":                 "example-org",
		"NGC_API_KEY":                         "key",
		"SITE_INPUTS":                         "/w/site-inputs",
	}}
	for k, v := range env {
		l.env[k] = v
	}
	if err := os.WriteFile(l.file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return l
}

func (l *steps) values() map[string]string {
	l.t.Helper()
	f, err := os.Open(l.file)
	if err != nil {
		l.t.Fatal(err)
	}
	defer f.Close()
	out := map[string]string{}
	s := bufio.NewScanner(f)
	for s.Scan() {
		if k, v, ok := strings.Cut(s.Text(), "="); ok {
			out[k] = v
		}
	}
	return out
}

func (l *steps) set(k, v string) {
	l.t.Helper()
	f, err := os.OpenFile(l.file, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		l.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(k + "=" + v + "\n"); err != nil {
		l.t.Fatal(err)
	}
}

// step runs one step and returns its error output, failing the test when
// the step's outcome is not the one wanted.
func (l *steps) step(wantOK bool, args ...string) string {
	l.t.Helper()
	path := script
	if l.script != "" {
		path = l.script
	}
	cmd := exec.CommandContext(l.t.Context(), l.shell, append([]string{path}, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "STEP_ENV=" + l.file}
	for k, v := range l.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	for k, v := range l.values() {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	out, err := cmd.CombinedOutput()
	if (err == nil) != wantOK {
		l.t.Fatalf("%s %v: err = %v, want ok = %t\n%s", l.shell, args, err, wantOK, out)
	}
	return string(out)
}

func expect(t *testing.T, got, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
}

func TestStreamEnvReadsOneStreamFromThePlan(t *testing.T) {
	p := plan(t)
	for _, sh := range shells(t) {
		l := newSteps(t, sh, nil)
		l.step(true, "stream-env", p, "", "forge-l40s-amd64")
		expect(t, l.values(), map[string]string{
			"COMBINATION":                      "combo-1",
			"SITE_NVKE_CONTROLLER_VERSION":     "v0.2.0-3-gabcdef12",
			"NVKE_CONTROLLER_VERSION_STRATEGY": "commitDescribe",
			"CLI_VERSION":                      "v0.3.0-3-gabcdef12",
			"CLI_REF":                          "oci://registry.example/org/nvkectl:v0.3.0-3-gabcdef12-linux-amd64",
			"KUBERNETES_VERSION":               "v1.36.0",
			"OS_IMAGE_AMD64":                   "https://cdn.example/image-amd64.qcow2",
			"OS_IMAGE_BOOTLOADER_ARM64":        "https://cdn.example/bootloader-arm64.raw",
			"ARCH":                             "amd64",
			"PROVIDER":                         "forge",
			"GPU":                              "l40s",
			"UBUNTU":                           "24.04",
			"PLAN_COMMIT":                      git(t, "rev-parse", "HEAD"),
		})
	}
}

// A stream's environment can install another controller than the plan names.
func TestStreamEnvTakesTheSiteControllerOverride(t *testing.T) {
	p := plan(t)
	for _, sh := range shells(t) {
		l := newSteps(t, sh, map[string]string{"QUALIFY_E2E_SITE_CONTROLLER_VERSION": "v9.9.9"})
		l.step(true, "stream-env", p, "", "forge-l40s-amd64")
		expect(t, l.values(), map[string]string{"SITE_NVKE_CONTROLLER_VERSION": "v9.9.9"})
	}
}

func TestStreamEnvRefusesAStreamThePlanLacks(t *testing.T) {
	p := plan(t)
	for _, sh := range shells(t) {
		if out := newSteps(t, sh, nil).step(false, "stream-env", p, "", "nope"); !strings.Contains(out, "no stream nope") {
			t.Errorf("output = %q, want it to name the stream", out)
		}
	}
}

// TestMatrixHasOneEntryPerStream checks that the matrix has an entry for every
// stream in the plan.
func TestMatrixHasOneEntryPerStream(t *testing.T) {
	p := plan(t)
	for _, sh := range shells(t) {
		out, err := exec.CommandContext(t.Context(), sh, script, "matrix", p).Output()
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(string(out), `"stream":`); got != 3 {
			t.Errorf("matrix has %d entries, want 3: %s", got, out)
		}
	}
}

// A stream's parameters reach the steps as the variables they read, and a
// stream that names none leaves them empty.
func TestStreamEnvEmitsTheStreamsParameters(t *testing.T) {
	p := plan(t)
	for _, sh := range shells(t) {
		l := newSteps(t, sh, nil)
		l.step(true, "stream-env", p, "", "forge-cpu-amd64-perf")
		expect(t, l.values(), map[string]string{
			"E2E_ENVIRONMENT":                "forge-perf",
			"E2E_TENANT_WORKERS":             "3",
			"E2E_MONITORING_WORKERS":         "1",
			"E2E_TENANT_CONTROL_PLANE_NODES": "3",
			"SUITE_TIMEOUT_MINUTES":          "215",
			"E2E_KAPS_BENCH_RECIPES":         "nvke-scale/cluster-density-v2,nvke-scale/scalability-node-density-cni",
		})

		l = newSteps(t, sh, nil)
		l.step(true, "stream-env", p, "", "forge-l40s-amd64")
		expect(t, l.values(), map[string]string{
			"E2E_ENVIRONMENT":                "",
			"E2E_TENANT_WORKERS":             "",
			"E2E_MONITORING_WORKERS":         "",
			"E2E_TENANT_CONTROL_PLANE_NODES": "",
			"SUITE_TIMEOUT_MINUTES":          "",
			"E2E_KAPS_BENCH_RECIPES":         "",
		})
	}
}

// The job's timeout follows from the suite's: the default suite timeout gives
// the job timeout the workflow always had, the GPU runtime adds its 65
// minutes to either, and a stream with kaps-bench recipes adds the 20 its
// review after the suite may take, which every entry carries as that step's own.
func TestMatrixDerivesTheJobTimeout(t *testing.T) {
	p := plan(t)
	for _, sh := range shells(t) {
		out, err := exec.CommandContext(t.Context(), sh, script, "matrix", p).Output()
		if err != nil {
			t.Fatal(err)
		}
		var matrix struct {
			Include []struct {
				Stream                      string `json:"stream"`
				Environment                 string `json:"environment"`
				TenantWorkers               string `json:"tenant_workers"`
				MonitoringWorkers           string `json:"monitoring_workers"`
				TenantControlPlaneNodes     string `json:"tenant_control_plane_nodes"`
				JobTimeoutMinutes           int    `json:"job_timeout_minutes"`
				JobTimeoutMinutesGPURuntime int    `json:"job_timeout_minutes_gpu_runtime"`
				KapsInsightTimeoutMinutes   int    `json:"kaps_insight_timeout_minutes"`
			} `json:"include"`
		}
		if err := json.Unmarshal(out, &matrix); err != nil {
			t.Fatalf("matrix is not JSON: %v\n%s", err, out)
		}
		type entry struct {
			environment, workers, monitoring, controlPlanes string
			timeout, gpuRuntime, review                     int
		}
		want := map[string]entry{
			"forge-l40s-amd64":     {"", "", "", "", 335, 400, 20},
			"dsx-cpu-arm64":        {"", "", "", "", 335, 400, 20},
			"forge-cpu-amd64-perf": {"forge-perf", "3", "1", "3", 420, 485, 20},
		}
		for _, e := range matrix.Include {
			got := entry{e.Environment, e.TenantWorkers, e.MonitoringWorkers, e.TenantControlPlaneNodes, e.JobTimeoutMinutes, e.JobTimeoutMinutesGPURuntime, e.KapsInsightTimeoutMinutes}
			if got != want[e.Stream] {
				t.Errorf("%s: %s matrix entry = %+v, want %+v", sh, e.Stream, got, want[e.Stream])
			}
		}
	}
}

func TestResolveAPublishedStream(t *testing.T) {
	p := plan(t)
	for _, sh := range shells(t) {
		l := newSteps(t, sh, nil)
		l.step(true, "stream-env", p, "", "forge-l40s-amd64")
		l.step(true, "resolve")
		expect(t, l.values(), map[string]string{
			"SITE_NVKE_CONTROLLER_BUILD": "0",
			"SITE_PROVISIONED_BUILD":     "0",
			"SITE_IMAGES":                "nvcr.io/example-org",
			"SITE_ARCH":                  "amd64",
			"SITE_ENVIRONMENT":           "forge",
			"SITE_TENANT_EXCLUDE":        "nico-dsx",
			"CAPABILITIES":               "arch=amd64,gpu=l40s,ubuntu=24.04",
			"SITE_CLI_BUILD":             "0",
			"SITE_CLI_REF":               "registry.example/org/nvkectl:v0.3.0-3-gabcdef12-linux-amd64",
			"SITE_NVKECTL":               "/w/site-inputs/nvkectl/nvkectl-linux-amd64",
			"OS_IMAGE_VERSIONS": "os-image-bootloader-amd64=https://cdn.example/bootloader-amd64.raw," +
				"os-image-amd64=https://cdn.example/image-amd64.qcow2," +
				"os-image-bootloader-arm64=https://cdn.example/bootloader-arm64.raw," +
				"os-image-arm64=https://cdn.example/image-arm64.qcow2," +
				"kube=v1.36.0,cni-ovn=1.2.3,kind=v0.30.0,clusterctl=v1.11.0,nerdctl=2.1.0",
			// The fixture's controller is described at the plan's commit, which is HEAD.
			"NVKE_CONTROLLER_COMMIT": git(t, "rev-parse", "HEAD"),
		})
	}
}

// A published controller's commit is the one its version came from: the plan's
// for a described version, the release tag's for a tagged one, and none for a
// described version a stream's environment swapped in, whose commit the plan
// does not hold.
func TestResolveNamesThePublishedControllersCommit(t *testing.T) {
	p := plan(t)
	tagged := taggedRepo(t, "controller/v9.9.9")
	for _, tc := range []struct {
		name     string
		script   string
		env      map[string]string
		after    map[string]string
		want     string
		wantSaid string
	}{
		{name: "a version described at the plan's commit", want: git(t, "rev-parse", "HEAD")},
		{
			name:   "a release tag, annotated, peeled to its commit",
			script: tagged.script,
			after:  map[string]string{"SITE_NVKE_CONTROLLER_VERSION": "v9.9.9", "NVKE_CONTROLLER_VERSION_STRATEGY": "gitTag"},
			want:   tagged.commit,
		},
		{
			name:   "a release tag swapped in for the plan's controller",
			script: tagged.script,
			env:    map[string]string{"QUALIFY_E2E_SITE_CONTROLLER_VERSION": "v9.9.9"},
			after:  map[string]string{"NVKE_CONTROLLER_VERSION_STRATEGY": "gitTag"},
			want:   tagged.commit,
		},
		{
			name:     "a described version swapped in for the plan's controller",
			env:      map[string]string{"QUALIFY_E2E_SITE_CONTROLLER_VERSION": "v9.9.9-1-g0123456"},
			want:     "",
			wantSaid: "its commit is unknown",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sh := range shells(t) {
				l := newSteps(t, sh, tc.env)
				l.script = tc.script
				l.step(true, "stream-env", p, "", "forge-l40s-amd64")
				for k, v := range tc.after {
					l.set(k, v)
				}
				out := l.step(true, "resolve")
				got, ok := l.values()["NVKE_CONTROLLER_COMMIT"]
				if !ok || got != tc.want {
					t.Errorf("%s: NVKE_CONTROLLER_COMMIT = %q (set: %t), want %q", sh, got, ok, tc.want)
				}
				if !strings.Contains(out, tc.wantSaid) {
					t.Errorf("%s: output = %q, want %q in it", sh, out, tc.wantSaid)
				}
			}
		})
	}
}

// tagged is a repository holding the script, with an annotated tag on its one commit.
type tagged struct{ script, commit string }

// taggedRepo copies the script into a new repository and tags its commit, so a
// tagged controller resolves without a fetch and without touching this clone's tags.
func taggedRepo(t *testing.T, tag string) tagged {
	t.Helper()
	copied := copiedScript(t)
	root := filepath.Join(filepath.Dir(copied), "..", "..")
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", append([]string{
			"-C", root, "-c", "user.name=test", "-c", "user.email=test@example.com",
			"-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false", "-c", "core.hooksPath=/dev/null",
		}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "--quiet")
	run("add", ".")
	run("commit", "--quiet", "-m", "the script")
	run("tag", "--annotate", "--message", "a release", tag)
	return tagged{script: copied, commit: run("rev-parse", "HEAD")}
}

// An empty version is how a run asks for a component to be built from the
// checkout, named by its commit.
func TestResolveBuildsWhatNamesNoVersion(t *testing.T) {
	p := plan(t)
	head := git(t, "rev-parse", "--short=12", "HEAD")
	for _, sh := range shells(t) {
		l := newSteps(t, sh, map[string]string{"SITE_IMAGE_REGISTRY": "ghcr"})
		l.step(true, "stream-env", p, "", "forge-l40s-amd64")
		l.set("SITE_NVKE_CONTROLLER_VERSION", "")
		l.set("CLI_VERSION", "")
		l.set("CAPI_PROVISIONED_VERSION", "")
		l.step(true, "resolve")
		expect(t, l.values(), map[string]string{
			"SITE_NVKE_CONTROLLER_BUILD":   "1",
			"SITE_NVKE_CONTROLLER_VERSION": head,
			"SITE_PROVISIONED_BUILD":       "1",
			"CAPI_PROVISIONED_VERSION":     head,
			"SITE_CLI_BUILD":               "1",
			"CLI_VERSION":                  head,
			"SITE_NVKECTL":                 "cli/dist/nvkectl-linux-amd64",
			"SITE_IMAGES":                  "ghcr.io/dsx-ai-factory/nvke",
			"NVKE_CONTROLLER_COMMIT":       git(t, "rev-parse", "HEAD"),
		})
	}
}

// Every image built here: nothing is pulled, so no registry credential is
// read, and the images are named under a prefix no registry answers to.
func TestResolveLocalNeedsNoRegistry(t *testing.T) {
	p := plan(t)
	for _, sh := range shells(t) {
		l := newSteps(t, sh, map[string]string{"SITE_IMAGE_REGISTRY": "local", "QUALIFY_E2E_NGC_ORG": "", "NGC_API_KEY": ""})
		l.step(true, "stream-env", p, "", "forge-l40s-amd64")
		l.set("SITE_NVKE_CONTROLLER_VERSION", "")
		l.set("CLI_VERSION", "")
		l.set("CAPI_PROVISIONED_VERSION", "")
		l.step(true, "resolve")
		expect(t, l.values(), map[string]string{"SITE_IMAGES": "localhost/nvke"})
	}
}

func TestResolveBuildsTheControllerForArm64(t *testing.T) {
	p := plan(t)
	for _, sh := range shells(t) {
		l := newSteps(t, sh, nil)
		l.step(true, "stream-env", p, "", "dsx-cpu-arm64")
		l.set("OS_IMAGE_AMD64", "https://cdn.example/image-amd64.qcow2")
		l.set("SITE_NVKE_CONTROLLER_VERSION", "")
		l.step(true, "resolve")
		expect(t, l.values(), map[string]string{"SITE_NVKE_CONTROLLER_BUILD": "1", "SITE_ARCH": "arm64"})
	}
}

func TestResolveMapsTheDSXProvider(t *testing.T) {
	p := plan(t)
	for _, sh := range shells(t) {
		l := newSteps(t, sh, nil)
		l.step(true, "stream-env", p, "", "dsx-cpu-arm64")
		l.set("OS_IMAGE_AMD64", "https://cdn.example/image-amd64.qcow2")
		l.step(true, "resolve")
		expect(t, l.values(), map[string]string{
			"SITE_ENVIRONMENT":    "dsx",
			"SITE_TENANT_EXCLUDE": "nico-forge",
			"CAPABILITIES":        "arch=arm64",
		})
	}
}

// TestResolveTakesTheStreamsEnvironment checks that a stream naming an
// environment resolves to it, with its provider's tenant exclusion.
func TestResolveTakesTheStreamsEnvironment(t *testing.T) {
	p := plan(t)
	for _, sh := range shells(t) {
		l := newSteps(t, sh, nil)
		l.step(true, "stream-env", p, "", "forge-cpu-amd64-perf")
		l.step(true, "resolve")
		expect(t, l.values(), map[string]string{
			"SITE_ENVIRONMENT":    "forge-perf",
			"SITE_TENANT_EXCLUDE": "nico-dsx",
			"CAPABILITIES":        "arch=amd64",
		})
	}
}

// An environment a stream names has to be one the suite has, for the stream's
// provider.
func TestResolveRefusesAnEnvironmentThatIsNotTheStreams(t *testing.T) {
	p := plan(t)
	for _, tc := range []struct{ name, environment, want string }{
		{"a file that does not exist", "forge-nope", "does not exist"},
		{"another provider's environment", "dsx", "does not declare provider: forge"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sh := range shells(t) {
				l := newSteps(t, sh, nil)
				l.step(true, "stream-env", p, "", "forge-l40s-amd64")
				l.set("E2E_ENVIRONMENT", tc.environment)
				if out := l.step(false, "resolve"); !strings.Contains(out, tc.want) {
					t.Errorf("output = %q, want %q in it", out, tc.want)
				}
			}
		})
	}
}

func TestResolveRefuses(t *testing.T) {
	p := plan(t)
	for _, tc := range []struct {
		name, stream string
		env          map[string]string
		after        map[string]string
		want         string
	}{
		{"an image without its bootloader", "dsx-cpu-arm64", nil, nil, "go together"},
		{"nvcr without an NGC key", "forge-l40s-amd64", map[string]string{"NGC_API_KEY": ""}, nil, "NGC_API_KEY"},
		{"an unknown registry", "forge-l40s-amd64", map[string]string{"SITE_IMAGE_REGISTRY": "quay"}, nil, "is not ghcr, nvcr or local"},
		{
			"local with an image to pull", "forge-l40s-amd64",
			map[string]string{"SITE_IMAGE_REGISTRY": "local"},
			map[string]string{"SITE_NVKE_CONTROLLER_VERSION": "", "CLI_VERSION": ""},
			"capi-provisioned would be pulled",
		},
		{
			"a workflow plan naming no capi-provisioned", "forge-l40s-amd64",
			map[string]string{"GITHUB_ACTIONS": "true"},
			map[string]string{"CAPI_PROVISIONED_VERSION": ""},
			"the plan names no capi-provisioned version",
		},
		{"a value with a line break", "forge-l40s-amd64", map[string]string{"QUALIFY_E2E_NGC_ORG": "example-org\nBASH_ENV=/tmp/x"}, nil, "has a line break in its value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sh := range shells(t) {
				l := newSteps(t, sh, tc.env)
				l.step(true, "stream-env", p, "", tc.stream)
				for k, v := range tc.after {
					l.set(k, v)
				}
				if out := l.step(false, "resolve"); !strings.Contains(out, tc.want) {
					t.Errorf("output = %q, want %q in it", out, tc.want)
				}
			}
		})
	}
}

// A caller that does not set a name a step reads is told which, rather than
// the step running on an empty value it did not choose.
func TestAStepRefusesAnUnsetInput(t *testing.T) {
	p := plan(t)
	for _, sh := range shells(t) {
		l := newSteps(t, sh, nil)
		l.step(true, "stream-env", p, "", "forge-l40s-amd64")
		delete(l.env, "SITE_INPUTS")
		if out := l.step(false, "resolve"); !strings.Contains(out, "resolve reads SITE_INPUTS") {
			t.Errorf("output = %q, want it to name SITE_INPUTS", out)
		}
	}
}

func TestConfigKeepsWhatItIsAskedTo(t *testing.T) {
	for _, tc := range []struct {
		site, tenant, keyDir string
		want                 string
	}{
		{"false", "false", "", ""},
		{"true", "false", "", "lifecycle:\n  preserveOnFailure: true\n"},
		{"false", "true", "", "lifecycle:\n  skipDelete: true\n"},
		{"true", "true", "", "lifecycle:\n  skipDelete: true\n"},
		{"false", "true", "/r/node-keys", "lifecycle:\n  skipDelete: true\n  nodeKeyDir: '/r/node-keys'\n"},
		{"false", "false", "/r/node-keys", "lifecycle:\n  nodeKeyDir: '/r/node-keys'\n"},
		// Unquoted, YAML would read " #1..." as a comment.
		{"false", "false", "/r/run #1/ron's/node-keys", "lifecycle:\n  nodeKeyDir: '/r/run #1/ron''s/node-keys'\n"},
	} {
		for _, sh := range shells(t) {
			config := filepath.Join(t.TempDir(), "e2e-config.yaml")
			l := newSteps(t, sh, map[string]string{
				"E2E_CONFIG":                      config,
				"NODE_USER":                       "",
				"SITE_NVKECTL":                    "/w/nvkectl",
				"SITE_DEPLOY_PATH_REF":            "",
				"SITE_IMAGES":                     "localhost/nvke",
				"SITE_NVKE_CONTROLLER_REPOSITORY": "nvke-controller",
				"KEEP_SITE":                       tc.site,
				"KEEP_TENANT":                     tc.tenant,
				"NODE_KEY_DIR":                    tc.keyDir,
			})
			l.step(true, "config")
			b, err := os.ReadFile(config)
			if err != nil {
				t.Fatal(err)
			}
			_, got, _ := strings.Cut(string(b), "lifecycle:\n")
			if got != "" {
				got = "lifecycle:\n" + got
			}
			if got != tc.want {
				t.Errorf("%s keep-site=%s keep-tenant=%s node-key-dir=%q: lifecycle = %q, want %q", sh, tc.site, tc.tenant, tc.keyDir, got, tc.want)
			}
		}
	}
}

// The key warning says a key is written, so it is given only when one will be:
// a dry run takes no machine.
func TestConfigWarnsOfTheNodeKeyOnlyWhenOneIsWritten(t *testing.T) {
	for _, dryRun := range []string{"true", "false"} {
		for _, sh := range shells(t) {
			l := newSteps(t, sh, map[string]string{
				"E2E_CONFIG":                      filepath.Join(t.TempDir(), "e2e-config.yaml"),
				"NODE_USER":                       "",
				"SITE_NVKECTL":                    "/w/nvkectl",
				"SITE_DEPLOY_PATH_REF":            "",
				"SITE_IMAGES":                     "localhost/nvke",
				"SITE_NVKE_CONTROLLER_REPOSITORY": "nvke-controller",
				"KEEP_SITE":                       "true",
				"KEEP_TENANT":                     "false",
				"NODE_KEY_DIR":                    "/r/node-keys",
				"DRY_RUN":                         dryRun,
			})
			out := l.step(true, "config")
			if warned := strings.Contains(out, "SSH key is written"); warned == (dryRun == "true") {
				t.Errorf("%s dry-run=%s: warned = %t\n%s", sh, dryRun, warned, out)
			}
		}
	}
}

// copiedScript is the script in a copy of the repository's layout, because the
// run step clears and writes the suite's outputs beside it.
func copiedScript(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	copied := filepath.Join(root, "release", "hack", "qualify-e2e.sh")
	for _, dir := range []string{filepath.Dir(copied), filepath.Join(root, "controller", "test", "e2e")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(copied, b, 0o700); err != nil {
		t.Fatal(err)
	}
	return copied
}

// dryRun runs the run step as a dry run from the copy, with the values a run
// step reads, the two a stream's parameters set, and the GPU runtime switch.
func dryRun(t *testing.T, sh, copied, workers, suite, gpuRuntime string, extra ...string) (string, error) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), sh, copied, "run")
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
		"STEP_ENV=" + filepath.Join(t.TempDir(), "steps.env"),
		"DRY_RUN=true", "KEEP_SITE=false", "KEEP_TENANT=false",
		"SITE_TENANT_EXCLUDE=nico-dsx", "SITE_STAGE=full", "SITE_ENVIRONMENT=forge-perf",
		"SITE_NVKE_CONTROLLER_VERSION=v0.3.0", "CLI_VERSION=v0.3.0", "CAPI_PROVISIONED_VERSION=v0.3.0",
		"OS_IMAGE_VERSIONS=os-image-amd64=https://cdn.example/image-amd64.qcow2", "CAPABILITIES=arch=amd64",
		"NVKE_CONTROLLER_NAMESPACE=", "NVKE_CONTROLLER_SERVICE=",
		"E2E_TENANT_WORKERS=" + workers, "E2E_MONITORING_WORKERS=", "E2E_TENANT_CONTROL_PLANE_NODES=", "E2E_MIN_WORKER_READY_PERCENT=", "E2E_WORKER_READINESS_GRACE_MINUTES=", "SUITE_TIMEOUT_MINUTES=" + suite,
		"TENANT_GPU_RUNTIME=" + gpuRuntime,
		"E2E_KAPS_BENCH_RECIPES=", "E2E_KAPS_BENCH_DIR=", "E2E_KAPS_BENCH_RECIPES_ROOT=",
		"NVKE_CONTROLLER_COMMIT=",
	}
	cmd.Env = append(cmd.Env, extra...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestRunDerivesTheTimeoutsAndPassesTheWorkers checks the suite arguments of a
// dry run: the timeouts follow the suite timeout, the GPU runtime moves them out
// by its 65 minutes, and the tenant workers, monitoring workers and GPU runtime
// flags are passed only when they are set.
func TestRunDerivesTheTimeoutsAndPassesTheWorkers(t *testing.T) {
	copied := copiedScript(t)
	for _, tc := range []struct {
		name, workers, monitoring, suite, gpuRuntime string
		want                                         []string
		notWant                                      string
	}{
		{"a stream naming nothing", "", "", "", "false", []string{"-ginkgo.timeout=150m -timeout 220m"}, "-e2e.tenant"},
		{"a perf stream", "3", "", "215", "false", []string{"-ginkgo.timeout=215m -timeout 285m", "  -e2e.tenant-workers=3\n"}, "-e2e.tenant-gpu-runtime"},
		{"a perf stream with a monitoring node", "3", "1", "215", "false", []string{"  -e2e.tenant-workers=3 -e2e.monitoring-workers=1\n"}, ""},
		{"the GPU runtime", "", "", "", "true", []string{"-ginkgo.timeout=215m -timeout 285m", "  -e2e.tenant-gpu-runtime\n"}, ""},
		{"the GPU runtime on a perf stream", "", "", "215", "true", []string{"-ginkgo.timeout=280m -timeout 350m"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sh := range shells(t) {
				out, err := dryRun(t, sh, copied, tc.workers, tc.suite, tc.gpuRuntime, "E2E_MONITORING_WORKERS="+tc.monitoring)
				if err != nil {
					t.Fatalf("%s run: %v\n%s", sh, err, out)
				}
				for _, want := range tc.want {
					if !strings.Contains(out, want) {
						t.Errorf("%s run: output = %q, want %q in it", sh, out, want)
					}
				}
				if tc.notWant != "" && strings.Contains(out, tc.notWant) {
					t.Errorf("%s run: output = %q, want no %q in it", sh, out, tc.notWant)
				}
			}
		})
	}
}

// TestRunMasksTheHostOfAWithheldURL checks that on Actions the run step masks
// a DSX API host alone, which GitHub's masking of the secret does not cover,
// and masks no fragment of the OpenSearch password.
func TestRunMasksTheHostOfAWithheldURL(t *testing.T) {
	copied := copiedScript(t)
	for _, tc := range []struct{ api, host string }{
		{"https://api.hall3.example:443/", "api.hall3.example"},
		{" https://api.hall3.example:443 ", "api.hall3.example"},
		{"\nhttps://api.hall3.example:443\n", "api.hall3.example"},
		{"https://[fd00::3]:443/", "fd00::3"},
	} {
		for _, sh := range shells(t) {
			out, err := dryRun(t, sh, copied, "", "", "false", "GITHUB_ACTIONS=true", "DSX_DATAHALL_3_API="+tc.api)
			if err != nil {
				t.Fatalf("%s run: %v\n%s", sh, err, out)
			}
			if !strings.Contains(out, "::add-mask::"+tc.host+"\n") {
				t.Errorf("%s run with %q: output = %q, want %s masked", sh, tc.api, out, tc.host)
			}
		}
	}
	for _, sh := range shells(t) {
		out, err := dryRun(t, sh, copied, "", "", "false", "GITHUB_ACTIONS=true",
			"KB_OPENSEARCH_URL=https://opensearch.example:9200", "KB_OPENSEARCH_PASS=p/ass",
			"INFERENCE_KEY=nvapi-k/ey", "SLACK_BOT_TOKEN=xoxb-1/2", "GITHUB_TOKEN=ghs/tok", "OPENSEARCH_PASSWORD=o/pass",
			"OPENSEARCH_URL=https://insight.example:9200")
		if err != nil {
			t.Fatalf("%s run: %v\n%s", sh, err, out)
		}
		if !strings.Contains(out, "::add-mask::opensearch.example\n") {
			t.Errorf("%s run: output = %q, want opensearch.example masked", sh, out)
		}
		// kaps-insight's names are a review's alone, so the run masks none of them.
		for _, fragment := range []string{"p", "nvapi-k", "xoxb-1", "ghs", "o", "insight.example"} {
			if strings.Contains(out, "::add-mask::"+fragment+"\n") {
				t.Errorf("%s run: output = %q, want no %q masked: a fragment of a password, or kaps-insight's", sh, out, fragment)
			}
		}
	}
}

// TestRunPassesTheKapsBenchSettings checks that a dry run shows the kaps-bench
// flags only when they are set, and leaves the timeouts as the suite's.
func TestRunPassesTheKapsBenchSettings(t *testing.T) {
	copied := copiedScript(t)
	for _, tc := range []struct {
		name    string
		extra   []string
		want    []string
		notWant string
	}{
		{"a stream running no kaps-bench", nil, nil, "-e2e.kaps-bench"},
		{
			"a stream running two recipes",
			[]string{"E2E_KAPS_BENCH_RECIPES=nvke-scale/cluster-density-v2,nvke-scale/scalability-node-density-cni", "E2E_KAPS_BENCH_DIR=/opt/kaps-bench", "E2E_KAPS_BENCH_RECIPES_ROOT=" + kapsRecipesRoot},
			[]string{"-e2e.kaps-bench-recipes=nvke-scale/cluster-density-v2,nvke-scale/scalability-node-density-cni", "-e2e.kaps-bench-dir=/opt/kaps-bench", "-e2e.kaps-bench-recipes-root=" + kapsRecipesRoot, "-ginkgo.timeout=150m -timeout 220m"},
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sh := range shells(t) {
				out, err := dryRun(t, sh, copied, "", "", "false", tc.extra...)
				if err != nil {
					t.Fatalf("%s run: %v\n%s", sh, err, out)
				}
				for _, want := range tc.want {
					if !strings.Contains(out, want) {
						t.Errorf("%s run: output = %q, want %q in it", sh, out, want)
					}
				}
				if tc.notWant != "" && strings.Contains(out, tc.notWant) {
					t.Errorf("%s run: output = %q, want no %q in it", sh, out, tc.notWant)
				}
			}
		})
	}
}

// TestRunPassesTheControllerCommit checks that a dry run shows the controller's
// commit as its own flag only when resolve named one, and never in -e2e.versions.
func TestRunPassesTheControllerCommit(t *testing.T) {
	const commit = "6c74357a1b2c3d4e5f60718293a4b5c6d7e8f901"
	copied := copiedScript(t)
	for _, tc := range []struct {
		name, commit, want, notWant string
	}{
		{"a commit resolve named", commit, "  -e2e.controller-commit=" + commit + "\n", ""},
		{"no commit", "", "", "-e2e.controller-commit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sh := range shells(t) {
				out, err := dryRun(t, sh, copied, "", "", "false", "NVKE_CONTROLLER_COMMIT="+tc.commit)
				if err != nil {
					t.Fatalf("%s run: %v\n%s", sh, err, out)
				}
				if !strings.Contains(out, tc.want) {
					t.Errorf("%s run: output = %q, want %q in it", sh, out, tc.want)
				}
				if tc.notWant != "" && strings.Contains(out, tc.notWant) {
					t.Errorf("%s run: output = %q, want no %q in it", sh, out, tc.notWant)
				}
				if _, versions, _ := strings.Cut(out, "-e2e.versions="); strings.Contains(strings.SplitN(versions, "\n", 2)[0], "commit") {
					t.Errorf("%s run: -e2e.versions carries the commit: %q", sh, out)
				}
			}
		})
	}
}

// TestRunPassesTheStreamSettingsToGoTest checks that a run hands go test the
// flags and timeout the dry run shows, through a go on PATH that records them.
func TestRunPassesTheStreamSettingsToGoTest(t *testing.T) {
	copied := copiedScript(t)
	bin := t.TempDir()
	argv := filepath.Join(t.TempDir(), "argv")
	fake := "#!/bin/sh\nprintf '%s\\n' \"$@\" >" + argv + "\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, sh := range shells(t) {
		out, err := dryRun(t, sh, copied, "3", "", "true", "DRY_RUN=false", "PATH="+bin+":"+os.Getenv("PATH"),
			"E2E_MONITORING_WORKERS=1", "E2E_TENANT_CONTROL_PLANE_NODES=3", "E2E_MIN_WORKER_READY_PERCENT=95", "E2E_WORKER_READINESS_GRACE_MINUTES=15", "E2E_KAPS_BENCH_RECIPES=nvke-scale/cluster-density-v2", "E2E_KAPS_BENCH_DIR=/opt/kaps-bench",
			"E2E_KAPS_BENCH_RECIPES_ROOT="+kapsRecipesRoot, "NVKE_CONTROLLER_COMMIT=6c74357a1b2c3d4e5f60718293a4b5c6d7e8f901")
		if err != nil {
			t.Fatalf("%s run: %v\n%s", sh, err, out)
		}
		b, err := os.ReadFile(argv)
		if err != nil {
			t.Fatal(err)
		}
		args := strings.Split(string(b), "\n")
		for _, want := range []string{
			"-e2e.tenant-workers=3", "-e2e.monitoring-workers=1", "-e2e.tenant-control-plane-nodes=3", "-e2e.min-worker-ready-percent=95", "-e2e.worker-readiness-grace=15m", "-e2e.tenant-gpu-runtime", "-ginkgo.timeout=215m",
			"-e2e.kaps-bench-recipes=nvke-scale/cluster-density-v2", "-e2e.kaps-bench-dir=/opt/kaps-bench", "-e2e.kaps-bench-recipes-root=" + kapsRecipesRoot,
			"-e2e.controller-commit=6c74357a1b2c3d4e5f60718293a4b5c6d7e8f901",
		} {
			if !slices.Contains(args, want) {
				t.Errorf("%s run: go test got %q, want %q among them", sh, args, want)
			}
		}
	}
}

// fakeKapsBench writes a kaps-bench to a new folder that records its arguments in calls and
// answers validate with the saved verdict named for each recipe, exiting 1 unless it is ok.
func fakeKapsBench(t *testing.T, verdicts map[string]string) (dir, calls string) {
	t.Helper()
	dir = t.TempDir()
	calls = filepath.Join(dir, "calls")
	fake := "#!/bin/sh\nprintf '%s\\n' \"$*\" >>" + calls + "\ncase \"$2\" in\n"
	for recipe, verdict := range verdicts {
		path, err := filepath.Abs(filepath.Join("testdata", "kaps-bench-validate", verdict+".jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		code := "1"
		if strings.HasPrefix(verdict, "ok-") {
			code = "0"
		}
		fake += recipe + ") cat " + path + "; exit " + code + " ;;\n"
	}
	fake += "esac\nexit 2\n"
	if err := os.WriteFile(filepath.Join(dir, "kaps-bench"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir, calls
}

func TestKapsBenchRecipesValidatesEveryRecipeAndPinsThePackage(t *testing.T) {
	for _, sh := range shells(t) {
		t.Log("Doing: validating two recipes on one kube-burner shim with a kaps-bench whose verdicts are ok")
		dir, calls := fakeKapsBench(t, map[string]string{
			"nvke-scale/cluster-density-v2":           "ok-cluster-density-v2",
			"nvke-scale/scalability-node-density-cni": "ok-scalability-node-density-cni",
		})
		l := newSteps(t, sh, map[string]string{
			"KAPS_RECIPES_ROOT":      "oci://nvcr.io/j7sbcjl3qgta/kaps-recipes:latest",
			"E2E_KAPS_BENCH_RECIPES": "nvke-scale/cluster-density-v2,nvke-scale/scalability-node-density-cni",
			"E2E_KAPS_BENCH_DIR":     dir,
			"E2E_TENANT_WORKERS":     "20",
		})
		l.step(true, "kaps-bench-recipes")

		t.Log("Testing: the step passes on the package the first validate resolved, pinned by digest")
		expect(t, l.values(), map[string]string{
			"E2E_KAPS_BENCH_RECIPES_ROOT": kapsRecipesRoot,
			"KAPS_BENCH_RECIPES_REVISION": "8175e48dd9f0ca814caa7caf5b28ae0f5fe6a272",
			"KAPS_BENCH_RECIPES_DIGEST":   "sha256:d6d21a3fd3d76f476e4f0f829397974ccf42dea4fe869183466d611f76d81ad5",
		})

		t.Log("Testing: every recipe is validated with the tenant's workers, the second against the pinned package")
		b, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		cache := filepath.Join(dir, "cache")
		want := "validate nvke-scale/cluster-density-v2 --recipes-root oci://nvcr.io/j7sbcjl3qgta/kaps-recipes:latest --cache-dir " + cache + " --env NODE_COUNT=20\n" +
			"validate nvke-scale/scalability-node-density-cni --recipes-root " + kapsRecipesRoot + " --cache-dir " + cache + " --env NODE_COUNT=20\n"
		if string(b) != want {
			t.Errorf("%s: kaps-bench calls = %q, want %q", sh, b, want)
		}
	}
}

func TestKapsBenchRecipesRefuses(t *testing.T) {
	for _, tc := range []struct {
		name, first, second, workers, want string
	}{
		{"a shim the cache lacks and the registry refuses", "ok-cluster-density-v2", "shim-pull-failed", "20", "check pull"},
		{"a recipe kaps-bench refuses after the package pull", "select-tool-refused", "ok-scalability-node-density-cni", "20", "select.tool"},
		{"a recipe the package does not hold", "recipe-not-found", "ok-scalability-node-density-cni", "20", "recipe: lstat"},
		{"a stream with no tenant workers", "ok-cluster-density-v2", "ok-scalability-node-density-cni", "", "tenantWorkers"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sh := range shells(t) {
				dir, _ := fakeKapsBench(t, map[string]string{
					"nvke-scale/cluster-density-v2":           tc.first,
					"nvke-scale/scalability-node-density-cni": tc.second,
				})
				l := newSteps(t, sh, map[string]string{
					"KAPS_RECIPES_ROOT":      "oci://nvcr.io/j7sbcjl3qgta/kaps-recipes:latest",
					"E2E_KAPS_BENCH_RECIPES": "nvke-scale/cluster-density-v2,nvke-scale/scalability-node-density-cni",
					"E2E_KAPS_BENCH_DIR":     dir,
					"E2E_TENANT_WORKERS":     tc.workers,
				})
				t.Log("Testing: the step fails, says why, and pins no package")
				if out := l.step(false, "kaps-bench-recipes"); !strings.Contains(out, tc.want) {
					t.Errorf("%s: output = %q, want it to contain %q", sh, out, tc.want)
				}
				if root, ok := l.values()["E2E_KAPS_BENCH_RECIPES_ROOT"]; ok {
					t.Errorf("%s: E2E_KAPS_BENCH_RECIPES_ROOT = %q, want it unset", sh, root)
				}
			}
		})
	}
}

// TestArtifactsCollectKapsBenchResults checks that the artifacts step lists
// kaps-bench's results and that a run removes a stale archive first.
func TestArtifactsCollectKapsBenchResults(t *testing.T) {
	copied := copiedScript(t)
	results := filepath.Join(filepath.Dir(copied), "..", "..", "controller", "test", "e2e", "kaps-bench-results.tar.gz")
	for _, sh := range shells(t) {
		if err := os.WriteFile(results, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.CommandContext(t.Context(), sh, copied, "artifacts").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "/controller/test/e2e/kaps-bench-results.tar.gz\n") {
			t.Errorf("%s artifacts: err = %v, output = %q, want kaps-bench-results.tar.gz listed", sh, err, out)
		}

		if out, err := dryRun(t, sh, copied, "", "", "false"); err != nil {
			t.Fatalf("%s run: %v\n%s", sh, err, out)
		}
		if _, err := os.Stat(results); !os.IsNotExist(err) {
			t.Errorf("%s run: stale kaps-bench-results.tar.gz is still there: %v", sh, err)
		}
	}
}

// TestArtifactsCollectTheArtifactsDirectory checks that the artifacts step lists
// the suite's artifacts directory, and that a run removes one an earlier run
// left rather than stopping on it.
func TestArtifactsCollectTheArtifactsDirectory(t *testing.T) {
	copied := copiedScript(t)
	dir := filepath.Join(filepath.Dir(copied), "..", "..", "controller", "test", "e2e", "qualify-e2e-artifacts")
	for _, sh := range shells(t) {
		if err := os.MkdirAll(filepath.Join(dir, "kube-bench"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "kube-bench", "summary.txt"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.CommandContext(t.Context(), sh, copied, "artifacts").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "/controller/test/e2e/qualify-e2e-artifacts\n") {
			t.Errorf("%s artifacts: err = %v, output = %q, want qualify-e2e-artifacts listed", sh, err, out)
		}

		if out, err := dryRun(t, sh, copied, "", "", "false"); err != nil {
			t.Fatalf("%s run: %v\n%s", sh, err, out)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s run: stale qualify-e2e-artifacts is still there: %v", sh, err)
		}
	}
}

// TestArtifactsCollectKapsInsightsReviews checks that the artifacts step lists
// the kaps-insight step's folder, and that a run removes one an earlier run left.
func TestArtifactsCollectKapsInsightsReviews(t *testing.T) {
	copied := copiedScript(t)
	dir := filepath.Join(filepath.Dir(copied), "..", "..", "controller", "test", "e2e", "kaps-insight")
	for _, sh := range shells(t) {
		if err := os.MkdirAll(filepath.Join(dir, "run-a"), 0o700); err != nil {
			t.Fatal(err)
		}
		out, err := exec.CommandContext(t.Context(), sh, copied, "artifacts").CombinedOutput()
		if err != nil || !strings.Contains(string(out), "/controller/test/e2e/kaps-insight\n") {
			t.Errorf("%s artifacts: err = %v, output = %q, want kaps-insight listed", sh, err, out)
		}

		if out, err := dryRun(t, sh, copied, "", "", "false"); err != nil {
			t.Fatalf("%s run: %v\n%s", sh, err, out)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s run: stale kaps-insight is still there: %v", sh, err)
		}
	}
}

// The values the kaps-insight tests give the step, each of which the fake
// kaps-insight writes into its review for withhold to find.
const (
	insightOpenSearch = "https://opensearch.example:9200"
	insightPassword   = "open-search-pass"
	insightGitHub     = "ghs_example-token"
	insightJumpHost   = "jump-1.example"
	insightIssuer     = "https://issuer.example/realms/nvke"
)

// fakeDocker writes a docker to bin that plays kaps-insight review for each run
// copied into a container: a run whose id starts with broken exits 1, one
// starting with nojunit writes no junit.xml, one starting with failed also
// writes brief.json, and every one writes summary.md and junit.xml naming the
// step's credentials, as a review that leaked them would. With a file named
// review in state, it writes that file's text as each of the four files
// instead. It records each call in state/calls, and keeps what was copied into
// container cN under state/cN/run.
//
// bin and state are under a folder whose name has a space and an apostrophe,
// so the fake reads its state folder from a file beside it rather than having
// the path quoted into it.
func fakeDocker(t *testing.T) (bin, state string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "it's here")
	bin, state = filepath.Join(root, "bin"), filepath.Join(root, "state")
	for _, d := range []string{bin, state} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bin, "state-dir"), []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := `#!/bin/sh
state=$(cat "${0%/*}/state-dir")
printf '%s\n' "$*" >>"$state/calls"
case "$1" in
pull) exit "${FAKE_DOCKER_PULL_EXIT:-0}" ;;
create)
  n=$(( $(cat "$state/n" 2>/dev/null || echo 0) + 1 ))
  echo "$n" >"$state/n"
  mkdir "$state/c$n"
  echo "c$n"
  ;;
cp)
  case "$2" in
  c[0-9]*:*)
    c=${2%%:*}
    f=$(basename "${2#*:}")
    [ -f "$state/$c/out/$f" ] || { echo "Could not find the file $f" >&2; exit 1; }
    cp "$state/$c/out/$f" "$3"
    ;;
  *)
    c=${3%%:*}
    cp -Rp "$2" "$state/$c/run" && basename "$2" >"$state/$c/id"
    ;;
  esac
  ;;
start)
  c=$3
  id=$(cat "$state/$c/id")
  case "$id" in broken*) echo "can't read the run" >&2; exit 1 ;; esac
  mkdir -p "$state/$c/out"
  if [ -f "$state/review" ]; then
    for f in summary.md junit.xml brief.json explanations.json; do cp "$state/review" "$state/$c/out/$f"; done
    exit 0
  fi
  printf '# KPI review of %s\n\nread %s as %s through %s with %s for %s\n' "$id" "$OPENSEARCH_URL" "$OPENSEARCH_PASSWORD" "$FORGE_JUMP_HOST" "$GITHUB_TOKEN" "$SSA_ISSUER" >"$state/$c/out/summary.md"
  case "$id" in nojunit*) ;; *) printf '<testsuite name="%s" hostname="%s"/>\n' "$id" "$OPENSEARCH_URL" >"$state/$c/out/junit.xml" ;; esac
  case "$id" in failed*) echo '{}' >"$state/$c/out/brief.json" ;; esac
  ;;
rm) touch "$state/$3.removed" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, state
}

// kapsBenchResults writes dir/kaps-bench-results.tar.gz with a folder for each
// run id, as kaps-bench writes them: 0700 folders and 0600 files.
func kapsBenchResults(t *testing.T, dir string, runs ...string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, id := range runs {
		for _, name := range []string{id + "/", id + "/metadata.json", id + "/measurements/", id + "/measurements/kpi.json"} {
			h := &tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: 2}
			if strings.HasSuffix(name, "/") {
				h = &tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o700}
			}
			if err := tw.WriteHeader(h); err != nil {
				t.Fatal(err)
			}
			if h.Typeflag == tar.TypeReg {
				if _, err := tw.Write([]byte("{}")); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kaps-bench-results.tar.gz"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// insightSteps returns the steps with the kaps-insight step's inputs, a docker
// from bin on PATH, and the step summary and runner temp folder in their own files.
func insightSteps(t *testing.T, sh, bin string, env map[string]string) *steps {
	t.Helper()
	l := newSteps(t, sh, map[string]string{
		"PATH":                bin + ":" + os.Getenv("PATH"),
		"KAPS_INSIGHT_IMAGE":  "registry.example/kaps-insight:test",
		"RUNNER_TEMP":         t.TempDir(),
		"GITHUB_STEP_SUMMARY": filepath.Join(t.TempDir(), "summary.md"),
		"OPENSEARCH_URL":      insightOpenSearch,
		"OPENSEARCH_USERNAME": "kaps",
		"OPENSEARCH_PASSWORD": insightPassword,
		"INFERENCE_KEY":       "",
		"GITHUB_TOKEN":        insightGitHub,
		"SLACK_BOT_TOKEN":     "",
		"SLACK_CHANNEL":       "",
		"FORGE_JUMP_HOST":     insightJumpHost,
		"SSA_ISSUER":          insightIssuer,
	})
	for k, v := range env {
		l.env[k] = v
	}
	return l
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestKapsInsightReviewsEveryRun(t *testing.T) {
	for _, sh := range shells(t) {
		t.Log("Doing: reviewing an archive of three runs, one of which kaps-insight cannot read")
		bin, state := fakeDocker(t)
		dir := t.TempDir()
		kapsBenchResults(t, dir, "passed-run", "failed-run", "broken-run")
		l := insightSteps(t, sh, bin, nil)
		said := l.step(true, "kaps-insight", dir)

		t.Log("Testing: each run it could review has its own folder, and the one it could not has none and is named")
		out := filepath.Join(dir, "kaps-insight")
		for _, f := range []string{"passed-run/summary.md", "passed-run/junit.xml", "failed-run/summary.md", "failed-run/junit.xml", "failed-run/brief.json"} {
			if _, err := os.Stat(filepath.Join(out, f)); err != nil {
				t.Errorf("%s: %v", sh, err)
			}
		}
		for _, f := range []string{"passed-run/brief.json", "broken-run"} {
			if _, err := os.Stat(filepath.Join(out, f)); !os.IsNotExist(err) {
				t.Errorf("%s: %s is there: %v", sh, f, err)
			}
		}
		for _, want := range []string{"kaps-bench run broken-run", "reviewed 2 kaps-bench run(s); 1 could not be reviewed"} {
			if !strings.Contains(said, want) {
				t.Errorf("%s: output = %q, want %q in it", sh, said, want)
			}
		}

		t.Log("Testing: what kaps-insight wrote is scrubbed of the step's credentials, the run's jump host and the issuer")
		summary := readFile(t, filepath.Join(out, "passed-run", "summary.md"))
		if want := "# KPI review of passed-run\n\nread [withheld] as [withheld] through [withheld] with [withheld] for [withheld]\n"; summary != want {
			t.Errorf("%s: summary.md = %q, want %q", sh, summary, want)
		}
		if junit := readFile(t, filepath.Join(out, "passed-run", "junit.xml")); strings.Contains(junit, "opensearch.example") {
			t.Errorf("%s: junit.xml = %q, want the endpoint withheld", sh, junit)
		}

		t.Log("Testing: each scrubbed summary is in the job summary, and nothing else")
		job := readFile(t, l.env["GITHUB_STEP_SUMMARY"])
		if !strings.Contains(job, "# KPI review of passed-run") || !strings.Contains(job, "# KPI review of failed-run") ||
			strings.Contains(job, "broken-run") || strings.Contains(job, insightPassword) {
			t.Errorf("%s: job summary = %q, want the two scrubbed reviews", sh, job)
		}

		t.Log("Testing: every credential reaches the container by name, never by value, and without --slack")
		calls := readFile(t, filepath.Join(state, "calls"))
		for _, name := range []string{"OPENSEARCH_URL", "OPENSEARCH_USERNAME", "OPENSEARCH_PASSWORD", "INFERENCE_KEY", "GITHUB_TOKEN", "SLACK_BOT_TOKEN", "SLACK_CHANNEL"} {
			if !strings.Contains(calls, " -e "+name+" ") {
				t.Errorf("%s: docker calls = %q, want -e %s", sh, calls, name)
			}
		}
		for _, value := range []string{insightOpenSearch, insightPassword, insightGitHub, insightIssuer} {
			if strings.Contains(calls, value) {
				t.Errorf("%s: docker calls = %q, want no %q", sh, calls, value)
			}
		}
		// The issuer is the step's only for withhold: kaps-insight is not given it.
		if strings.Contains(calls, " -e SSA_ISSUER ") {
			t.Errorf("%s: docker calls = %q, want no -e SSA_ISSUER", sh, calls)
		}
		if want := " registry.example/kaps-insight:test review --run-dir /tmp/run --out /tmp/out\n"; strings.Count(calls, want) != 3 {
			t.Errorf("%s: docker calls = %q, want three of %q", sh, calls, want)
		}

		t.Log("Testing: each container drops every capability and cannot gain privileges")
		for _, line := range strings.Split(calls, "\n") {
			if strings.HasPrefix(line, "create ") && (!strings.Contains(line, " --cap-drop ALL ") || !strings.Contains(line, " --security-opt no-new-privileges ")) {
				t.Errorf("%s: %q, want --cap-drop ALL and --security-opt no-new-privileges", sh, line)
			}
		}

		t.Log("Testing: no file came out of a container straight into kaps-insight/, where the upload would find it unscrubbed")
		for _, line := range strings.Split(calls, "\n") {
			if strings.HasPrefix(line, "cp c") && strings.Contains(line, out) {
				t.Errorf("%s: %q copies into %s", sh, line, out)
			}
		}

		t.Log("Testing: the run folders were readable by the image's user, and nothing is left behind")
		for c := 1; c <= 3; c++ {
			run := filepath.Join(state, "c"+strconv.Itoa(c), "run")
			for path, want := range map[string]os.FileMode{run: 0o005, filepath.Join(run, "metadata.json"): 0o004, filepath.Join(run, "measurements", "kpi.json"): 0o004} {
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm()&want != want {
					t.Errorf("%s: %s is %v, want others to have %v", sh, path, info.Mode().Perm(), want)
				}
			}
			if _, err := os.Stat(filepath.Join(state, "c"+strconv.Itoa(c)+".removed")); err != nil {
				t.Errorf("%s: container c%d was not removed: %v", sh, c, err)
			}
		}
		if left, err := os.ReadDir(l.env["RUNNER_TEMP"]); err != nil || len(left) != 0 {
			t.Errorf("%s: RUNNER_TEMP holds %v (%v), want nothing", sh, left, err)
		}
	}
}

// A Slack note needs both the token and the channel, so --slack is given only with both.
func TestKapsInsightPostsToSlackOnlyWithATokenAndAChannel(t *testing.T) {
	for _, tc := range []struct {
		name, token, channel string
		want                 bool
	}{
		{"both", "xoxb-example", "C0EXAMPLE", true},
		{"a token and no channel", "xoxb-example", "", false},
		{"a channel and no token", "", "C0EXAMPLE", false},
		{"neither", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sh := range shells(t) {
				bin, state := fakeDocker(t)
				dir := t.TempDir()
				kapsBenchResults(t, dir, "passed-run")
				insightSteps(t, sh, bin, map[string]string{"SLACK_BOT_TOKEN": tc.token, "SLACK_CHANNEL": tc.channel}).step(true, "kaps-insight", dir)
				calls := readFile(t, filepath.Join(state, "calls"))
				if got := strings.Contains(calls, "--out /tmp/out --slack\n"); got != tc.want {
					t.Errorf("%s: --slack given = %t, want %t: %q", sh, got, tc.want, calls)
				}
				for _, value := range []string{tc.token, tc.channel} {
					if value != "" && strings.Contains(calls, value) {
						t.Errorf("%s: docker calls = %q, want no %q", sh, calls, value)
					}
				}
			}
		})
	}
}

// A review that cannot be finished leaves nothing in kaps-insight/ and nothing
// in the job summary: not one without junit.xml, and not one withhold could
// not scrub, which never went there to be scrubbed.
func TestKapsInsightKeepsNoReviewItCouldNotFinish(t *testing.T) {
	for _, tc := range []struct {
		name, run string
		env       map[string]string
		want      string
	}{
		{"a junit.xml that cannot be copied out", "nojunit-run", nil, "could not copy junit.xml of kaps-bench run nojunit-run"},
		{
			"a review withhold cannot scrub", "passed-run",
			map[string]string{"OPENSEARCH_URL": insightOpenSearch + "\nhttps://second.example"},
			"could not scrub the review of kaps-bench run passed-run",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sh := range shells(t) {
				bin, state := fakeDocker(t)
				dir := t.TempDir()
				kapsBenchResults(t, dir, tc.run)
				l := insightSteps(t, sh, bin, tc.env)
				said := l.step(true, "kaps-insight", dir)
				for _, want := range []string{tc.want, "reviewed 0 kaps-bench run(s); 1 could not be reviewed"} {
					if !strings.Contains(said, want) {
						t.Errorf("%s: output = %q, want %q in it", sh, said, want)
					}
				}
				if _, err := os.Stat(filepath.Join(dir, "kaps-insight", tc.run)); !os.IsNotExist(err) {
					t.Errorf("%s: kaps-insight/%s is there: %v", sh, tc.run, err)
				}
				if job, err := os.ReadFile(l.env["GITHUB_STEP_SUMMARY"]); err == nil && len(job) > 0 {
					t.Errorf("%s: job summary = %q, want nothing", sh, job)
				}
				if _, err := os.Stat(filepath.Join(state, "c1.removed")); err != nil {
					t.Errorf("%s: the container was not removed: %v", sh, err)
				}
				if left, err := os.ReadDir(l.env["RUNNER_TEMP"]); err != nil || len(left) != 0 {
					t.Errorf("%s: RUNNER_TEMP holds %v (%v), want nothing", sh, left, err)
				}
			}
		})
	}
}

// With nothing to review, or no image, the step says why and ends 0, and leaves
// no review from an earlier run.
func TestKapsInsightEndsCleanlyWithNothingToReview(t *testing.T) {
	for _, tc := range []struct {
		name    string
		archive bool
		env     map[string]string
		want    string
	}{
		{"no archive", false, nil, "no kaps-bench run to review"},
		{"an image that cannot be pulled", true, map[string]string{"FAKE_DOCKER_PULL_EXIT": "1"}, "could not pull registry.example/kaps-insight:test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sh := range shells(t) {
				bin, state := fakeDocker(t)
				dir := t.TempDir()
				if tc.archive {
					kapsBenchResults(t, dir, "passed-run")
				}
				stale := filepath.Join(dir, "kaps-insight", "old-run")
				if err := os.MkdirAll(stale, 0o700); err != nil {
					t.Fatal(err)
				}
				if out := insightSteps(t, sh, bin, tc.env).step(true, "kaps-insight", dir); !strings.Contains(out, tc.want) {
					t.Errorf("%s: output = %q, want %q in it", sh, out, tc.want)
				}
				if _, err := os.Stat(filepath.Dir(stale)); !os.IsNotExist(err) {
					t.Errorf("%s: an earlier review is still there: %v", sh, err)
				}
				if calls, err := os.ReadFile(filepath.Join(state, "calls")); err == nil && strings.Contains(string(calls), "create") {
					t.Errorf("%s: a container was created: %q", sh, calls)
				}
			}
		})
	}
}

// TestRunRefusesASuiteTimeoutThatIsNotANumber checks that a suite timeout that
// is not a number of minutes stops the run step.
func TestRunRefusesASuiteTimeoutThatIsNotANumber(t *testing.T) {
	copied := copiedScript(t)
	for _, sh := range shells(t) {
		out, err := dryRun(t, sh, copied, "", "abc", "false")
		if err == nil || !strings.Contains(out, "not a number of minutes") {
			t.Errorf("%s run: err = %v, output = %q, want it to refuse the timeout", sh, err, out)
		}
	}
}

// bash reads a script as it runs it. A step must not read past its own
// dispatch, or a run that outlives an edit to the script resumes in the
// edited text: here, a line appended after the dispatch.
func TestAStepReadsNothingPastTheDispatch(t *testing.T) {
	p := plan(t)
	b, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(t.TempDir(), "release", "hack", "qualify-e2e.sh")
	if err := os.MkdirAll(filepath.Dir(copied), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(copied, append(b, []byte("\nnot-a-step-command\n")...), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, sh := range shells(t) {
		out, err := exec.CommandContext(t.Context(), sh, copied, "matrix", p).CombinedOutput()
		if err != nil || strings.Contains(string(out), "not-a-step-command") {
			t.Errorf("%s matrix ran past the dispatch: err = %v\n%s", sh, err, out)
		}
	}
}

func TestWithholdScrubsJumpHostsAndTheIssuer(t *testing.T) {
	for _, sh := range shells(t) {
		dir := t.TempDir()
		text := "through jump-1.example:22 and jump-2.example\nissuer https://issuer.example/ and https://issuer.example\nkept\n"
		for _, f := range []string{"qualify-e2e.log", "qualify-e2e.report.json", "site-cluster-state.txt"} {
			if err := os.WriteFile(filepath.Join(dir, f), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		l := newSteps(t, sh, map[string]string{
			"FORGE_JUMP_HOST":        "jump-1.example",
			"FORGE_SITE_2_JUMP_HOST": "jump-2.example",
			"SSA_ISSUER":             "https://issuer.example/",
		})
		l.step(true, "withhold", dir)
		want := "through [withheld]:22 and [withheld]\nissuer [withheld] and [withheld]\nkept\n"
		for _, f := range []string{"qualify-e2e.log", "qualify-e2e.report.json", "site-cluster-state.txt"} {
			got, err := os.ReadFile(filepath.Join(dir, f))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Errorf("%s: %s scrubbed to %q, want %q", sh, f, got, want)
			}
		}
	}
}

// A value that holds another is scrubbed whole, though its variable comes second.
func TestWithholdScrubsAValueThatHoldsAnother(t *testing.T) {
	for _, sh := range shells(t) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "qualify-e2e.log"), []byte("through jump.example and jump.example-perf\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		l := newSteps(t, sh, map[string]string{
			"FORGE_JUMP_HOST":      "jump.example",
			"FORGE_PERF_JUMP_HOST": "jump.example-perf",
		})
		l.step(true, "withhold", dir)
		got, err := os.ReadFile(filepath.Join(dir, "qualify-e2e.log"))
		if err != nil {
			t.Fatal(err)
		}
		if want := "through [withheld] and [withheld]\n"; string(got) != want {
			t.Errorf("%s: scrubbed to %q, want %q", sh, got, want)
		}
	}
}

func TestWithholdScrubsTheDSXAPIHosts(t *testing.T) {
	for _, sh := range shells(t) {
		dir := t.TempDir()
		text := "Post \"https://api.hall3.example/realms/r/token\": dial tcp: lookup api.hall3.example: no such host\nsite hall3-site kept\n"
		if err := os.WriteFile(filepath.Join(dir, "qualify-e2e.log"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		l := newSteps(t, sh, map[string]string{
			"DSX_DATAHALL_3_API":     "https://api.hall3.example",
			"DSX_DATAHALL_3_SITE_ID": "hall3-site",
		})
		l.step(true, "withhold", dir)
		want := "Post \"[withheld]/realms/r/token\": dial tcp: lookup [withheld]: no such host\nsite hall3-site kept\n"
		got, err := os.ReadFile(filepath.Join(dir, "qualify-e2e.log"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s: scrubbed to %q, want %q", sh, got, want)
		}
	}
}

func TestWithholdScrubsTheOpenSearchEndpoint(t *testing.T) {
	for _, sh := range shells(t) {
		dir := t.TempDir()
		text := "ping opensearch: Get \"https://opensearch.example:9200\": dial tcp: lookup opensearch.example: no such host\nuser kaps kept\n"
		if err := os.WriteFile(filepath.Join(dir, "qualify-e2e.log"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		l := newSteps(t, sh, map[string]string{
			"KB_OPENSEARCH_URL":  "https://opensearch.example:9200",
			"KB_OPENSEARCH_USER": "kaps",
		})
		l.step(true, "withhold", dir)
		want := "ping opensearch: Get \"[withheld]\": dial tcp: lookup [withheld]: no such host\nuser kaps kept\n"
		got, err := os.ReadFile(filepath.Join(dir, "qualify-e2e.log"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != want {
			t.Errorf("%s: scrubbed to %q, want %q", sh, got, want)
		}
	}
}

// A password is scrubbed as the whole value, and text matching only its host or trimmed form stays.
func TestWithholdScrubsTheOpenSearchPassword(t *testing.T) {
	for _, tc := range []struct{ pass, kept string }{
		{`p/a&s|s\w.o*r[d]^$`, "p kept"},
		{"x@y", "y"},
		{"pw:1234", "pw"},
	} {
		for _, sh := range shells(t) {
			dir := t.TempDir()
			text := "basic auth " + tc.pass + " refused\n" + tc.kept + "\n"
			if err := os.WriteFile(filepath.Join(dir, "qualify-e2e.log"), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			l := newSteps(t, sh, map[string]string{"KB_OPENSEARCH_PASS": tc.pass})
			l.step(true, "withhold", dir)
			want := "basic auth [withheld] refused\n" + tc.kept + "\n"
			got, err := os.ReadFile(filepath.Join(dir, "qualify-e2e.log"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != want {
				t.Errorf("%s with %q: scrubbed to %q, want %q", sh, tc.pass, got, want)
			}
		}
	}
}

// A password holding a newline is scrubbed line by line, and the values withheld after it still are.
func TestWithholdScrubsThePasswordLineByLine(t *testing.T) {
	for _, tc := range []struct{ name, pass, text, want string }{
		{"a trailing newline", "s3cr3t-value\n", "basic auth s3cr3t-value refused\n", "basic auth [withheld] refused\n"},
		{"a newline in the middle", "first-half\nsecond-half", "basic auth first-half\nsecond-half refused\n", "basic auth [withheld]\n[withheld] refused\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, sh := range shells(t) {
				dir := t.TempDir()
				text := tc.text + "ping Get \"https://opensearch.example:9200\": lookup opensearch.example: no such host\nissuer https://issuer.example/\n"
				if err := os.WriteFile(filepath.Join(dir, "qualify-e2e.log"), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
				l := newSteps(t, sh, map[string]string{
					"KB_OPENSEARCH_PASS": tc.pass,
					"KB_OPENSEARCH_URL":  "https://opensearch.example:9200",
					"SSA_ISSUER":         "https://issuer.example/",
				})
				l.step(true, "withhold", dir)
				want := tc.want + "ping Get \"[withheld]\": lookup [withheld]: no such host\nissuer [withheld]\n"
				got, err := os.ReadFile(filepath.Join(dir, "qualify-e2e.log"))
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != want {
					t.Errorf("%s with %q: scrubbed to %q, want %q", sh, tc.pass, got, want)
				}
			}
		})
	}
}

// A review's withhold scrubs kaps-insight's credentials from all four of its
// files: the endpoint by its host too, and each token and password whole, so a
// fragment of one that looks like a host stays where it occurs alone.
func TestWithholdScrubsKapsInsightsReview(t *testing.T) {
	for _, sh := range shells(t) {
		t.Log("Doing: a review whose four files name every kaps-insight credential")
		bin, state := fakeDocker(t)
		text := "read https://opensearch.example:9200 (opensearch.example) as pass/word\n" +
			"model key nvapi-key/abc, slack xoxb-1/2, github ghs_tok\n" +
			"kept: pass nvapi-key xoxb-1\n"
		if err := os.WriteFile(filepath.Join(state, "review"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		kapsBenchResults(t, dir, "passed-run")
		insightSteps(t, sh, bin, map[string]string{
			"OPENSEARCH_URL":      "https://opensearch.example:9200",
			"OPENSEARCH_PASSWORD": "pass/word",
			"INFERENCE_KEY":       "nvapi-key/abc",
			"SLACK_BOT_TOKEN":     "xoxb-1/2",
			"GITHUB_TOKEN":        "ghs_tok",
		}).step(true, "kaps-insight", dir)
		t.Log("Testing: each file is scrubbed of the credentials and keeps their fragments")
		want := "read [withheld] ([withheld]) as [withheld]\n" +
			"model key [withheld], slack [withheld], github [withheld]\n" +
			"kept: pass nvapi-key xoxb-1\n"
		for _, f := range []string{"summary.md", "junit.xml", "brief.json", "explanations.json"} {
			if got := readFile(t, filepath.Join(dir, "kaps-insight", "passed-run", f)); got != want {
				t.Errorf("%s: %s scrubbed to %q, want %q", sh, f, got, want)
			}
		}
	}
}

// The suite's withhold reads the run's own values and never kaps-insight's,
// which a shell running qualify local may export for anything else. An
// OPENSEARCH_URL with a line break, which no withhold can scrub, neither fails
// the suite's withhold nor is taken out of its files, while a review's
// withhold scrubs the same endpoint.
func TestWithholdLeavesKapsInsightsCredentialsToItsReview(t *testing.T) {
	const url = "https://insight.example:9200"
	for _, sh := range shells(t) {
		t.Log("Doing: the suite's withhold, with kaps-insight's names exported beside the run's jump host")
		dir := t.TempDir()
		log := filepath.Join(dir, "qualify-e2e.log")
		if err := os.WriteFile(log, []byte("read "+url+" with ghs_tok through jump-1.example\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, exported := range []string{url, url + "\nhttps://second.example"} {
			l := newSteps(t, sh, map[string]string{
				"OPENSEARCH_URL":  exported,
				"GITHUB_TOKEN":    "ghs_tok",
				"INFERENCE_KEY":   "nvapi-key",
				"FORGE_JUMP_HOST": "jump-1.example",
			})
			l.step(true, "withhold", dir)
		}
		t.Log("Testing: the run's jump host is scrubbed and kaps-insight's values are left")
		if got, want := readFile(t, log), "read "+url+" with ghs_tok through [withheld]\n"; got != want {
			t.Errorf("%s: qualify-e2e.log scrubbed to %q, want %q", sh, got, want)
		}

		t.Log("Doing: a review that names the same endpoint")
		bin, state := fakeDocker(t)
		if err := os.WriteFile(filepath.Join(state, "review"), []byte("read "+url+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		reviewed := t.TempDir()
		kapsBenchResults(t, reviewed, "passed-run")
		insightSteps(t, sh, bin, map[string]string{"OPENSEARCH_URL": url}).step(true, "kaps-insight", reviewed)
		t.Log("Testing: the review's withhold scrubs it")
		if got, want := readFile(t, filepath.Join(reviewed, "kaps-insight", "passed-run", "summary.md")), "read [withheld]\n"; got != want {
			t.Errorf("%s: the review's summary.md scrubbed to %q, want %q", sh, got, want)
		}
	}
}

// The host alone is taken from the URL as the provider reads it: trimmed, and
// without an IPv6 address's brackets.
func TestWithholdScrubsThePaddedOrBracketedAPIHost(t *testing.T) {
	for _, tc := range []struct{ api, text, want string }{
		{
			" https://api.hall3.example:443 ",
			"Post \"https://api.hall3.example:443/realms/r/token\": dial tcp: lookup api.hall3.example: no such host\n",
			"Post \"[withheld]/realms/r/token\": dial tcp: lookup [withheld]: no such host\n",
		},
		{
			"https://[fd00::3]:443",
			"Post \"https://[fd00::3]:443/realms/r/token\": x509: certificate is valid for other.example, not fd00::3\n",
			"Post \"[withheld]/realms/r/token\": x509: certificate is valid for other.example, not [withheld]\n",
		},
		{
			"https://kaps:hunter2@api.hall3.example:443",
			"Post \"https://kaps:hunter2@api.hall3.example:443/realms/r/token\": dial tcp: lookup api.hall3.example: no such host\n",
			"Post \"[withheld]/realms/r/token\": dial tcp: lookup [withheld]: no such host\n",
		},
	} {
		for _, sh := range shells(t) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "qualify-e2e.log"), []byte(tc.text), 0o600); err != nil {
				t.Fatal(err)
			}
			l := newSteps(t, sh, map[string]string{"DSX_DATAHALL_3_API": tc.api})
			l.step(true, "withhold", dir)
			got, err := os.ReadFile(filepath.Join(dir, "qualify-e2e.log"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("%s with %q: scrubbed to %q, want %q", sh, tc.api, got, tc.want)
			}
		}
	}
}
