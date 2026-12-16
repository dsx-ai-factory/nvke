// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"flag"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// kapsRecipesRoot is a recipe package pinned the way the kaps-bench-recipes step pins one.
const kapsRecipesRoot = "oci://nvcr.io/j7sbcjl3qgta/kaps-recipes:8175e48dd9f0ca814caa7caf5b28ae0f5fe6a272@sha256:d6d21a3fd3d76f476e4f0f829397974ccf42dea4fe869183466d611f76d81ad5"

func TestKapsBenchFlags(t *testing.T) {
	for _, name := range []string{"e2e.kaps-bench-recipes", "e2e.kaps-bench-dir", "e2e.kaps-bench-recipes-root"} {
		t.Log("Testing: -" + name + " is registered and empty by default, so a stream without recipes runs none")
		f := flag.Lookup(name)
		require.NotNil(t, f, name)
		require.Empty(t, f.DefValue, name)
	}
	t.Log("Testing: -e2e.controller-commit is registered and empty by default, so a run that names none publishes no component")
	f := flag.Lookup("e2e.controller-commit")
	require.NotNil(t, f)
	require.Empty(t, f.DefValue)
}

func TestParseControllerCommit(t *testing.T) {
	const full = "6c74357a1b2c3d4e5f60718293a4b5c6d7e8f901"
	for _, tc := range []struct {
		name  string
		value string
		ok    bool
	}{
		{name: "a full commit", value: full, ok: true},
		{name: "a SHA-256 commit", value: strings.Repeat("ab", 32), ok: true},
		{name: "the shortest commit kaps-bench takes", value: "6c74357", ok: true},
		{name: "no commit", value: "", ok: true},
		{name: "a commit too short to name one", value: "6c7435"},
		{name: "a commit longer than SHA-256", value: strings.Repeat("a", 65)},
		{name: "an upper-case commit", value: strings.ToUpper(full)},
		{name: "a version in place of a commit", value: "v0.24.0-3-g6c74357"},
		{name: "a commit with a trailing newline", value: full + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commit, err := parseControllerCommit(tc.value)
			if tc.ok {
				t.Log("Testing: the commit is kept as given")
				require.NoError(t, err)
				require.Equal(t, tc.value, commit)
				return
			}
			t.Log("Testing: the value is refused before a machine is taken, not when kaps-bench publishes")
			require.ErrorContains(t, err, "-e2e.controller-commit")
			require.Empty(t, commit)
		})
	}
}

func TestParseKapsBenchRecipes(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		expected []string
	}{
		{name: "one recipe", value: "nvke-scale/cluster-density-v2", expected: []string{"nvke-scale/cluster-density-v2"}},
		{name: "two recipes in order", value: "nvke-scale/cluster-density-v2,nvke-scale/scalability-node-density-cni", expected: []string{"nvke-scale/cluster-density-v2", "nvke-scale/scalability-node-density-cni"}},
		{name: "an empty value", value: ""},
		{name: "an empty entry", value: "nvke-scale/cluster-density-v2,"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recipes, err := parseKapsBenchRecipes(tc.value)
			if tc.expected == nil {
				t.Log("Testing: an empty entry is refused, so kaps-bench is never run with an empty recipe")
				require.ErrorContains(t, err, "empty")
				require.Nil(t, recipes)
				return
			}
			t.Log("Testing: the recipes come back in the order given")
			require.NoError(t, err)
			require.Equal(t, tc.expected, recipes)
		})
	}
}

func TestRequireKapsBenchTools(t *testing.T) {
	t.Setenv("KB_OPENSEARCH_URL", "")
	t.Log("Doing: helm and kubectl on PATH, complete kaps-bench folders, and copies that each lack one piece")
	t.Setenv("PATH", writeTools(t, map[string]string{"helm": "", "kubectl": ""}))
	folder := func() string {
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, "kaps-bench"), nil, 0o700))
		require.NoError(t, os.Mkdir(filepath.Join(dir, "cache"), 0o700))
		return dir
	}
	without := func(file string) string {
		dir := folder()
		require.NoError(t, os.Remove(filepath.Join(dir, file)))
		return dir
	}
	notExecutable := func(file string) string {
		dir := folder()
		require.NoError(t, os.Chmod(filepath.Join(dir, file), 0o600))
		return dir
	}
	dir := folder()
	file := filepath.Join(dir, "kaps-bench.yaml")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	wd, err := os.Getwd()
	require.NoError(t, err)
	relative, err := filepath.Rel(wd, dir)
	require.NoError(t, err)
	recipes := []string{"nvke-scale/cluster-density-v2"}
	tests := []struct {
		name     string
		recipes  []string
		dir      string
		root     string
		expected []string
	}{
		{name: "no recipes needs nothing"},
		{name: "everything is here", recipes: recipes, dir: dir, root: kapsRecipesRoot},
		{name: "no folder named", recipes: recipes, root: kapsRecipesRoot, expected: []string{"E2E_KAPS_BENCH_DIR"}},
		{name: "a folder that does not exist", recipes: recipes, dir: filepath.Join(dir, "absent"), root: kapsRecipesRoot, expected: []string{"-e2e.kaps-bench-dir"}},
		{name: "a file in place of the folder", recipes: recipes, dir: file, root: kapsRecipesRoot, expected: []string{"is not a folder"}},
		{name: "a relative folder path", recipes: recipes, dir: relative, root: kapsRecipesRoot, expected: []string{"is not an absolute path"}},
		{name: "no kaps-bench in the folder", recipes: recipes, dir: without("kaps-bench"), root: kapsRecipesRoot, expected: []string{"has no kaps-bench to run"}},
		{name: "a kaps-bench without the execute bit", recipes: recipes, dir: notExecutable("kaps-bench"), root: kapsRecipesRoot, expected: []string{"has no kaps-bench to run", "permission denied"}},
		{name: "no package cache in the folder", recipes: recipes, dir: without("cache"), root: kapsRecipesRoot, expected: []string{"has no package cache"}},
		{name: "no recipe package named", recipes: recipes, dir: dir, expected: []string{"E2E_KAPS_BENCH_RECIPES_ROOT"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Testing: each missing piece is named in the one error")
			err := requireKapsBenchTools(tc.recipes, tc.dir, tc.root)
			if len(tc.expected) == 0 {
				require.NoError(t, err)
				return
			}
			for _, want := range tc.expected {
				require.ErrorContains(t, err, want)
			}
			if tc.name != "no package cache in the folder" {
				t.Log("Testing: one cause gives one error, so a missing folder names no package cache")
				require.NotContains(t, err.Error(), "package cache")
			}
		})
	}

	for _, tc := range []struct {
		name     string
		recipes  []string
		tools    map[string]string
		expected []string
	}{
		{name: "no helm on PATH", recipes: recipes, tools: map[string]string{"kubectl": ""}, expected: []string{"helm is not on PATH"}},
		{name: "no kubectl on PATH", recipes: recipes, tools: map[string]string{"helm": ""}, expected: []string{"kubectl is not on PATH"}},
		{name: "neither on PATH", recipes: recipes, expected: []string{"helm is not on PATH", "kubectl is not on PATH"}},
		{name: "neither on PATH and no recipes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: a complete kaps-bench folder with only this case's tools on PATH")
			t.Setenv("PATH", writeTools(t, tc.tools))
			err := requireKapsBenchTools(tc.recipes, dir, kapsRecipesRoot)
			if len(tc.expected) == 0 {
				t.Log("Testing: a run with no kaps-bench recipes needs neither tool")
				require.NoError(t, err)
				return
			}
			t.Log("Testing: each tool missing from PATH is named, since the suite installs Prometheus with them")
			for _, want := range tc.expected {
				require.ErrorContains(t, err, want)
			}
		})
	}

	for _, tc := range []struct {
		name     string
		url      string
		pass     string
		expected string
	}{
		{name: "a password line the redactor cannot hide", url: "https://opensearch.example.test:9200", pass: "abc\nlong-secret-value", expected: "KB_OPENSEARCH_PASS"},
		{name: "a one-line password long enough to redact", url: "https://opensearch.example.test:9200", pass: "long-secret-value"},
		{name: "no endpoint checks no password", pass: "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: a complete folder with this case's OpenSearch endpoint and password")
			t.Setenv("KB_OPENSEARCH_URL", tc.url)
			t.Setenv("KB_OPENSEARCH_PASS", tc.pass)
			err := requireKapsBenchTools(recipes, dir, kapsRecipesRoot)
			if tc.expected == "" {
				t.Log("Testing: the password is accepted")
				require.NoError(t, err)
				return
			}
			t.Log("Testing: the run is refused, naming the variable and no line of its value")
			require.ErrorContains(t, err, tc.expected)
			for line := range strings.SplitSeq(tc.pass, "\n") {
				require.NotContains(t, err.Error(), line)
			}
		})
	}
}

func TestKapsBenchRunArgs(t *testing.T) {
	local := []string{
		"run", "nvke-scale/cluster-density-v2",
		"--recipes-root", kapsRecipesRoot,
		"--cache-dir", "/k/cache",
		"--kubeconfig", "/w/kubeconfig",
		"--cluster-context", "/w/cluster-context.yaml",
		"--output-dir", "/w/output",
		"--env", "NODE_COUNT=20",
		"--prometheus-namespace", "monitoring",
		"--non-blocking",
	}
	publish := []string{"--subject", "kind=release", "--subject", "release.version=v0.24.0", "--subject", "release.source=nvke"}
	for _, tc := range []struct {
		name        string
		publishArgs []string
		want        []string
	}{
		{name: "a run that does not publish", want: local},
		{name: "a published run ends with its tag and subject flags", publishArgs: publish, want: append(slices.Clone(local), publish...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Testing: kaps-bench runs the pinned recipe offline from the cache against the tenant's 20 workers")
			got := kapsBenchRunArgs("nvke-scale/cluster-density-v2", kapsRecipesRoot, "/k", "/w/kubeconfig", "/w/cluster-context.yaml", "/w/output", 20, tc.publishArgs)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestKapsBenchPublishArgs(t *testing.T) {
	const commit = "6c74357a1b2c3d4e5f60718293a4b5c6d7e8f901"
	release := []string{"--subject", "kind=release", "--subject", "release.version=v0.24.0", "--subject", "release.source=nvke"}
	component := []string{
		"--subject", "component.name=nvke",
		"--subject", "component.repo=https://github.com/dsx-ai-factory/nvke",
		"--subject", "component.commit=" + commit,
	}
	actions := map[string]string{
		"GITHUB_SERVER_URL":  "https://github.com",
		"GITHUB_REPOSITORY":  "dsx-ai-factory/nvke",
		"GITHUB_RUN_ID":      "42",
		"GITHUB_RUN_ATTEMPT": "2",
	}
	runURL := []string{"--tag", "ci_job_url=https://github.com/dsx-ai-factory/nvke/actions/runs/42/attempts/2"}
	for _, tc := range []struct {
		name   string
		vars   map[string]string
		commit string
		want   []string
	}{
		{
			name: "a GitHub Actions run links its attempt",
			vars: actions,
			want: append(slices.Clone(runURL), release...),
		},
		{
			name: "a run with no run ID has no ci_job_url",
			vars: map[string]string{"GITHUB_SERVER_URL": "https://github.com", "GITHUB_REPOSITORY": "dsx-ai-factory/nvke"},
			want: release,
		},
		{
			name:   "a GitHub Actions run with its commit names the component after the release",
			vars:   actions,
			commit: commit,
			want:   slices.Concat(runURL, release, component),
		},
		{
			name:   "a run outside GitHub Actions with its commit names the component",
			commit: commit,
			want:   slices.Concat(release, component),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: the publish flags for release v0.24.0, with the commit when the run knows it")
			args := kapsBenchPublishArgs("v0.24.0", tc.commit, func(name string) string { return tc.vars[name] })
			t.Log("Testing: the run's subject is the release, with this repository at the commit only when there is one, " +
				"tagged inside GitHub Actions with its run")
			require.Equal(t, tc.want, args)
		})
	}
}

func TestKapsBenchClusterContext(t *testing.T) {
	t.Log("Testing: the cluster context names the tenant and the UID of its kube-system namespace")
	document, err := kapsBenchClusterContext("az41-ganesh-test", "209b2b00-e17b-4d05-8073-dccbed7ef5f0")
	require.NoError(t, err)
	require.Equal(t, "cluster:\n  name: az41-ganesh-test\n  uuid: 209b2b00-e17b-4d05-8073-dccbed7ef5f0\n", string(document))
}

func TestKapsBenchOpenSearchEnv(t *testing.T) {
	for _, tc := range []struct {
		name string
		vars map[string]string
		want []string
	}{
		{
			name: "no endpoint passes nothing, credentials included",
			vars: map[string]string{"KB_OPENSEARCH_USER": "kaps", "KB_OPENSEARCH_PASS": "pass"},
		},
		{
			name: "an endpoint passes the settings that are set and nothing else",
			vars: map[string]string{
				"KB_OPENSEARCH_URL":   "https://opensearch.example.test:9200",
				"KB_OPENSEARCH_PASS":  "pass",
				"KB_OPENSEARCH_USER":  "",
				"KB_OPENSEARCH_OTHER": "not-passed",
				"FORGE_PERF_API_KEY":  "not-passed",
			},
			want: []string{"KB_OPENSEARCH_URL=https://opensearch.example.test:9200", "KB_OPENSEARCH_PASS=pass"},
		},
		{
			name: "an endpoint with every setting passes all three in order",
			vars: map[string]string{
				"KB_OPENSEARCH_URL":  "https://opensearch.example.test:9200",
				"KB_OPENSEARCH_USER": "kaps",
				"KB_OPENSEARCH_PASS": "pass",
			},
			want: []string{
				"KB_OPENSEARCH_URL=https://opensearch.example.test:9200",
				"KB_OPENSEARCH_USER=kaps",
				"KB_OPENSEARCH_PASS=pass",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: pick kaps-bench's OpenSearch settings from the runner's environment")
			env := kapsBenchOpenSearchEnv(func(name string) string { return tc.vars[name] })
			t.Log("Testing: only the three settings kaps-bench reads reach it, and only with an endpoint")
			require.Equal(t, tc.want, env)
		})
	}
}

func TestKeepKapsBenchResults(t *testing.T) {
	tests := []struct {
		name       string
		work       string
		specFailed bool
		expected   string
	}{
		{name: "the recipe passed, so lost results fail it", work: t.TempDir(), expected: "archiving"},
		{name: "the recipe failed, so its failure stays the verdict", work: t.TempDir(), specFailed: true},
		{name: "no setup ran, so there is nothing to archive", work: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), "kaps-bench-results.tar.gz")
			t.Log("Testing: an output dir kaps-bench never wrote leaves no archive behind")
			err := keepKapsBenchResults(tc.work, archive, tc.specFailed)
			if tc.expected == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.expected)
			}
			require.NoFileExists(t, archive)
		})
	}

	t.Run("the recipe passed, so its results are archived without the run's withheld values", func(t *testing.T) {
		work := t.TempDir()
		require.NoError(t, os.MkdirAll(filepath.Join(work, "output"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(work, "output", "preflight.json"), []byte(`{"server":"https://api.example.test:6443"}`), 0o600))
		archive := filepath.Join(t.TempDir(), "kaps-bench-results.tar.gz")
		t.Log("Testing: the values the run withholds reach the archive's redaction")
		require.NoError(t, keepKapsBenchResults(work, archive, false, "api.example.test"))
		require.Equal(t, map[string]string{"preflight.json": `{"server":"https://[redacted by the e2e suite]:6443"}`}, readKapsBenchArchive(t, archive))
	})
}

func TestKapsBenchSetupRunsOnce(t *testing.T) {
	tests := []struct {
		name     string
		step     func() (string, error)
		expected string
	}{
		{name: "a setup that succeeds", step: func() (string, error) { return "/tmp/kaps-bench-1", nil }},
		{name: "a setup whose cluster context cannot be read", step: func() (string, error) {
			return "", errors.New(`namespaces "kube-system" is forbidden`)
		}, expected: `namespaces "kube-system" is forbidden`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var setup kapsBenchSetup
			calls := 0
			step := func() (string, error) { calls++; return tc.step() }
			t.Log("Testing: no earlier failure and no setup yet means the recipe runs")
			require.Empty(t, setup.skipReason(false))

			first, firstErr := setup.ensure(step)
			second, secondErr := setup.ensure(step)
			t.Log("Testing: two recipes set up once and see the same dir and error")
			require.Equal(t, 1, calls)
			require.Equal(t, first, second)
			require.Equal(t, firstErr, secondErr)
			if tc.expected == "" {
				require.NoError(t, firstErr)
				require.Equal(t, "/tmp/kaps-bench-1", first)
				require.Empty(t, setup.skipReason(true), "a failed recipe does not skip the next one")
				return
			}
			require.ErrorContains(t, firstErr, tc.expected)
			require.Empty(t, first)
			t.Log("Testing: later recipes skip, naming the setup failure")
			require.Contains(t, setup.skipReason(false), "kaps-bench was not set up for the tenant: ")
		})
	}

	t.Run("an earlier tenant failure skips before any setup", func(t *testing.T) {
		var setup kapsBenchSetup
		require.Equal(t, "an earlier check on this tenant failed", setup.skipReason(true))
	})

	t.Run("a setup that panics", func(t *testing.T) {
		var setup kapsBenchSetup
		require.Panics(t, func() { _, _ = setup.ensure(func() (string, error) { panic("relay closed") }) })
		t.Log("Testing: the stored error stays, so no recipe reads a half-written work dir")
		work, err := setup.ensure(func() (string, error) { t.Fatal("set up twice"); return "", nil })
		require.Empty(t, work)
		require.ErrorContains(t, err, "the kaps-bench setup did not finish")
	})
}

func TestInstallPrometheus(t *testing.T) {
	const (
		crd      = "echo customresourcedefinition.apiextensions.k8s.io/prometheuses.monitoring.coreos.com"
		cr       = "echo prometheus.monitoring.coreos.com/prometheus-kube-prometheus-prometheus"
		getCRD   = "get crd prometheuses.monitoring.coreos.com --ignore-not-found -o name"
		getCR    = "get prometheuses.monitoring.coreos.com --namespace monitoring -o name"
		wait     = "wait prometheuses.monitoring.coreos.com --all --namespace monitoring --for=condition=Available --timeout 5m0s"
		listPods = "get pods --namespace monitoring --selector app.kubernetes.io/name=prometheus,app.kubernetes.io/managed-by=prometheus-operator -o json"
		pending  = `printf '%s\n' '{"items":[{"metadata":{"name":"prometheus-prometheus-kube-prometheus-prometheus-0"},` +
			`"status":{"phase":"Pending","conditions":[{"type":"Ready","status":"False","reason":"ContainersNotReady"}],` +
			`"containerStatuses":[{"name":"prometheus","state":{"waiting":{"reason":"ImagePullBackOff"}}}]}}]}'`
	)
	tests := []struct {
		name                  string
		crd, prometheus, wait string
		pods, helm            string
		installs              bool
		calls, expected       []string
	}{
		{name: "no Prometheus on the tenant", prometheus: cr, installs: true, calls: []string{getCRD, getCR, wait}},
		{name: "a Prometheus already on the tenant", crd: crd, prometheus: cr, calls: []string{getCRD, getCR, wait}},
		{
			name:     "kubectl cannot reach the tenant",
			crd:      "echo 'error: You must be logged in to the server (Unauthorized)' >&2; exit 1",
			calls:    []string{getCRD},
			expected: []string{"kubectl get crd prometheuses.monitoring.coreos.com --ignore-not-found -o name: exit status 1", "(Unauthorized)"},
		},
		{
			name:     "helm fails the install",
			helm:     "echo 'Error: INSTALLATION FAILED: context deadline exceeded' >&2; exit 1",
			installs: true,
			calls:    []string{getCRD},
			expected: []string{"helm install prometheus kube-prometheus-stack", "INSTALLATION FAILED"},
		},
		{
			name:     "the CRD is there but no Prometheus in monitoring",
			crd:      crd,
			calls:    []string{getCRD, getCR},
			expected: []string{"no Prometheus in namespace monitoring"},
		},
		{
			name:       "Prometheus never becomes Available",
			prometheus: cr,
			wait:       "echo 'error: timed out waiting for the condition on prometheuses/prometheus-kube-prometheus-prometheus' >&2; exit 1",
			pods:       pending,
			installs:   true,
			calls:      []string{getCRD, getCR, wait, listPods},
			expected: []string{
				"kubectl " + wait + ": exit status 1", "timed out waiting for the condition",
				"prometheus-prometheus-kube-prometheus-prometheus-0 phase Pending, ready false",
				"Ready=False ContainersNotReady", "container prometheus waiting ImagePullBackOff",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: kubectl and helm stand-ins on PATH that record their arguments in the run dir")
			kubectl := `printf '%s\n' "$*" >> "${HOME}/kubectl.calls"` + "\n" +
				`case "$1 $2" in` + "\n" +
				`"get crd") ` + tc.crd + " ;;\n" +
				`"get prometheuses.monitoring.coreos.com") ` + tc.prometheus + " ;;\n" +
				`"wait prometheuses.monitoring.coreos.com") ` + tc.wait + " ;;\n" +
				`"get pods") ` + tc.pods + " ;;\n" +
				"esac\n"
			helm := `printf '%s\n' "$@" > "${HOME}/helm.args"` + "\n" + tc.helm
			t.Setenv("PATH", writeTools(t, map[string]string{"kubectl": kubectl, "helm": helm}))
			run := &tenantToolRun{dir: t.TempDir()}

			err := installPrometheus(t.Context(), run)
			t.Log("Testing: kubectl asks for the CRD first, then waits for the Prometheus on either path")
			calls, readErr := os.ReadFile(filepath.Join(run.dir, "kubectl.calls"))
			require.NoError(t, readErr)
			require.Equal(t, tc.calls, strings.Split(strings.TrimSuffix(string(calls), "\n"), "\n"))
			if tc.installs {
				values := filepath.Join(run.dir, "kube-prometheus-stack-values.yaml")
				t.Log("Testing: with no CRD, helm installs the release kaps-bench expects and never upgrades one")
				helmArgs, helmErr := os.ReadFile(filepath.Join(run.dir, "helm.args"))
				require.NoError(t, helmErr)
				require.Equal(t, []string{
					"install", "prometheus", "kube-prometheus-stack",
					"--repo", "https://prometheus-community.github.io/helm-charts", "--version", "76.5.0",
					"--namespace", "monitoring", "--create-namespace",
					"--values", values,
					"--wait", "--timeout", "10m0s",
				}, strings.Split(strings.TrimSuffix(string(helmArgs), "\n"), "\n"))
				written, valuesErr := os.ReadFile(values)
				require.NoError(t, valuesErr)
				require.Equal(t, kubePrometheusStackValues, written)
			} else {
				t.Log("Testing: helm is never run, so a Prometheus already there is left as it is")
				require.NoFileExists(t, filepath.Join(run.dir, "helm.args"))
			}
			if len(tc.expected) == 0 {
				require.NoError(t, err)
				return
			}
			t.Log("Testing: the error names the command or namespace and carries what went wrong")
			for _, want := range tc.expected {
				require.ErrorContains(t, err, want)
			}
		})
	}
}

func TestKapsBenchTimeoutAndToken(t *testing.T) {
	t.Log("Testing: the token outlasts a recipe's own limit by five minutes")
	require.Equal(t, 35*time.Minute, kapsBenchTokenLifetime)

	t.Log("Testing: listing the groups, the stop grace and the pipe wait all end inside the limit")
	tools := tenantToolRun{stopGrace: kapsBenchStopGrace}
	stopped := kapsBenchRunTimeout() + aicrKillGrace + tools.waitDelay()
	require.Equal(t, 24*time.Minute+50*time.Second, kapsBenchRunTimeout())
	require.LessOrEqual(t, stopped, kapsBenchTimeout)
	require.Less(t, stopped, kapsBenchTokenLifetime)
}

func TestArchiveKapsBenchResults(t *testing.T) {
	const withheld = "jump-1.example.test"
	t.Log("Doing: an output dir laid out the way kaps-bench writes one, one file naming a withheld host")
	output := t.TempDir()
	run := "01a1c2e3-1f76-726d-8550-5149212bdcb2"
	require.NoError(t, os.MkdirAll(filepath.Join(output, run), 0o700))
	files := map[string]string{
		run + "/preflight.json": `{"checks":[{"name":"healthz","message":"dial tcp ` + withheld + `:443: connect: connection refused"}]}`,
		run + "/results.json":   `{"passed":true}`,
		"summary.txt":           "1 recipe ran\n",
	}
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(output, name), []byte(content), 0o600))
	}
	archive := filepath.Join(t.TempDir(), "kaps-bench-results.tar.gz")

	t.Log("Testing: with no withheld value, the archive holds every file under the output dir as written")
	require.NoError(t, archiveKapsBenchResults(output, archive))
	require.Equal(t, files, readKapsBenchArchive(t, archive))

	t.Log("Testing: a withheld value is replaced in every entry, and every other byte is kept")
	require.NoError(t, archiveKapsBenchResults(output, archive, withheld))
	redacted := maps.Clone(files)
	redacted[run+"/preflight.json"] = `{"checks":[{"name":"healthz","message":"dial tcp [redacted by the e2e suite]:443: connect: connection refused"}]}`
	require.Equal(t, redacted, readKapsBenchArchive(t, archive))

	t.Log("Testing: a failed rewrite keeps the archive already there")
	before, readErr := os.ReadFile(archive)
	require.NoError(t, readErr)
	require.ErrorContains(t, archiveKapsBenchResults(filepath.Join(output, "absent"), archive), "archiving")
	after, readErr := os.ReadFile(archive)
	require.NoError(t, readErr)
	require.Equal(t, before, after)

	t.Log("Testing: a rename that fails after the temp file is written leaves no temp file")
	blocked := filepath.Join(t.TempDir(), "kaps-bench-results.tar.gz")
	require.NoError(t, os.MkdirAll(filepath.Join(blocked, "run"), 0o700))
	require.ErrorContains(t, archiveKapsBenchResults(output, blocked), "archiving")
	entries, readErr := os.ReadDir(filepath.Dir(blocked))
	require.NoError(t, readErr)
	require.Len(t, entries, 1)
}

// readKapsBenchArchive returns each regular file in the tar.gz at path by its name.
func readKapsBenchArchive(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	gz, err := gzip.NewReader(f)
	require.NoError(t, err)
	files := map[string]string{}
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}
		require.NoError(t, err)
		if hdr.Typeflag == tar.TypeReg {
			content, err := io.ReadAll(tr)
			require.NoError(t, err)
			files[hdr.Name] = string(content)
		}
	}
}

// writeTools returns a new dir holding an executable shell script of each name with its body.
func writeTools(t *testing.T, scripts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range scripts {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o700))
	}
	return dir
}
