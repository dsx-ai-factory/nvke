// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseKapsBenchRunSpecs(t *testing.T) {
	tests := []struct {
		name     string
		value    string
		expected []string
	}{
		{name: "one run spec", value: "smoke/smoke.yaml", expected: []string{"smoke/smoke.yaml"}},
		{name: "two run specs in order", value: "smoke/smoke.yaml,netperf/hostnet-stream.yaml", expected: []string{"smoke/smoke.yaml", "netperf/hostnet-stream.yaml"}},
		{name: "an empty value", value: ""},
		{name: "an empty entry", value: "smoke/smoke.yaml,"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			specs, err := parseKapsBenchRunSpecs(tc.value)
			if tc.expected == nil {
				t.Log("Testing: an empty entry is refused, so kaps-bench is never run with an empty run spec")
				require.ErrorContains(t, err, "empty")
				require.Nil(t, specs)
				return
			}
			t.Log("Testing: the run specs come back in the order given")
			require.NoError(t, err)
			require.Equal(t, tc.expected, specs)
		})
	}
}

func TestRequireKapsBenchTools(t *testing.T) {
	t.Setenv("KB_OPENSEARCH_URL", "")
	t.Log("Doing: helm and kubectl on PATH, complete kaps-bench folders, and copies that each lack one piece")
	t.Setenv("PATH", writeTools(t, map[string]string{"helm": "", "kubectl": ""}))
	folder := func() string {
		dir := t.TempDir()
		for file, mode := range map[string]os.FileMode{
			"kaps-bench":                 0o700,
			"run-specs/smoke/smoke.yaml": 0o600,
		} {
			require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, file), nil, mode))
		}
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
	specs := []string{"smoke/smoke.yaml"}
	tests := []struct {
		name     string
		specs    []string
		dir      string
		expected []string
	}{
		{name: "no run specs needs nothing", dir: ""},
		{name: "everything is here", specs: specs, dir: dir},
		{name: "no folder named", specs: specs, dir: "", expected: []string{"E2E_KAPS_BENCH_DIR"}},
		{name: "a folder that does not exist", specs: specs, dir: filepath.Join(dir, "absent"), expected: []string{"-e2e.kaps-bench-dir"}},
		{name: "a file in place of the folder", specs: specs, dir: file, expected: []string{"is not a folder"}},
		{name: "a relative folder path", specs: specs, dir: relative, expected: []string{"is not an absolute path"}},
		{name: "no kaps-bench in the folder", specs: specs, dir: without("kaps-bench"), expected: []string{"has no kaps-bench to run"}},
		{name: "a kaps-bench without the execute bit", specs: specs, dir: notExecutable("kaps-bench"), expected: []string{"has no kaps-bench to run", "permission denied"}},
		{name: "a run spec the folder lacks", specs: []string{"smoke/smoke.yaml", "smoke/smok.yaml"}, dir: dir, expected: []string{"kaps-bench has no run spec smoke/smok.yaml"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Testing: each missing piece is named in the one error")
			err := requireKapsBenchTools(tc.specs, tc.dir)
			if len(tc.expected) == 0 {
				require.NoError(t, err)
				return
			}
			for _, want := range tc.expected {
				require.ErrorContains(t, err, want)
			}
			if tc.name != "a run spec the folder lacks" {
				t.Log("Testing: one cause gives one error, so a missing folder names no run spec")
				require.NotContains(t, err.Error(), "has no run spec")
			}
		})
	}

	for _, tc := range []struct {
		name     string
		specs    []string
		tools    map[string]string
		expected []string
	}{
		{name: "no helm on PATH", specs: specs, tools: map[string]string{"kubectl": ""}, expected: []string{"helm is not on PATH"}},
		{name: "no kubectl on PATH", specs: specs, tools: map[string]string{"helm": ""}, expected: []string{"kubectl is not on PATH"}},
		{name: "neither on PATH", specs: specs, expected: []string{"helm is not on PATH", "kubectl is not on PATH"}},
		{name: "neither on PATH and no run specs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: a complete kaps-bench folder with only this case's tools on PATH")
			t.Setenv("PATH", writeTools(t, tc.tools))
			err := requireKapsBenchTools(tc.specs, dir)
			if len(tc.expected) == 0 {
				t.Log("Testing: a run with no kaps-bench run specs needs neither tool")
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
			err := requireKapsBenchTools(specs, dir)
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
	for _, tc := range []struct {
		name        string
		publishTags []string
		want        []string
	}{
		{
			name: "no publish tags publishes locally",
			want: []string{
				"run", "smoke/smoke.yaml",
				"--kubeconfig", "/w/kubeconfig",
				"--cluster-context", "/w/cluster-context.yaml",
				"--output-dir", "/w/output",
				"--param", "NODE_COUNT=3",
				"--local-publisher",
			},
		},
		{
			name:        "publish tags publish to OpenSearch under them",
			publishTags: []string{"release_version=v0.24.0", "release_source=nvke"},
			want: []string{
				"run", "smoke/smoke.yaml",
				"--kubeconfig", "/w/kubeconfig",
				"--cluster-context", "/w/cluster-context.yaml",
				"--output-dir", "/w/output",
				"--param", "NODE_COUNT=3",
				"--tags", "release_version=v0.24.0",
				"--tags", "release_source=nvke",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Testing: kaps-bench runs the spec against the tenant's 3 workers, publishing locally only without publish tags")
			got := kapsBenchRunArgs("smoke/smoke.yaml", "/w/kubeconfig", "/w/cluster-context.yaml", "/w/output", 3, tc.publishTags)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestKapsBenchTags(t *testing.T) {
	for _, tc := range []struct {
		name string
		vars map[string]string
		want []string
	}{
		{
			name: "a GitHub Actions run links its attempt",
			vars: map[string]string{
				"GITHUB_SERVER_URL":  "https://github.com",
				"GITHUB_REPOSITORY":  "dsx-ai-factory/nvke",
				"GITHUB_RUN_ID":      "42",
				"GITHUB_RUN_ATTEMPT": "2",
			},
			want: []string{
				"ci_job_url=https://github.com/dsx-ai-factory/nvke/actions/runs/42/attempts/2",
				"release_version=v0.24.0",
				"release_source=nvke",
			},
		},
		{
			name: "a run with no run ID has no ci_job_url",
			vars: map[string]string{"GITHUB_SERVER_URL": "https://github.com", "GITHUB_REPOSITORY": "dsx-ai-factory/nvke"},
			want: []string{"release_version=v0.24.0", "release_source=nvke"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: the tags for release v0.24.0")
			tags := kapsBenchTags("v0.24.0", func(name string) string { return tc.vars[name] })
			t.Log("Testing: the run is tagged with its release and, inside GitHub Actions, its run")
			require.Equal(t, tc.want, tags)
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
		{name: "the run spec passed, so lost results fail it", work: t.TempDir(), expected: "archiving"},
		{name: "the run spec failed, so its failure stays the verdict", work: t.TempDir(), specFailed: true},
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

	t.Run("the run spec passed, so its results are archived without the run's withheld values", func(t *testing.T) {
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
			t.Log("Testing: no earlier failure and no setup yet means the run spec runs")
			require.Empty(t, setup.skipReason(false))

			first, firstErr := setup.ensure(step)
			second, secondErr := setup.ensure(step)
			t.Log("Testing: two run specs set up once and see the same dir and error")
			require.Equal(t, 1, calls)
			require.Equal(t, first, second)
			require.Equal(t, firstErr, secondErr)
			if tc.expected == "" {
				require.NoError(t, firstErr)
				require.Equal(t, "/tmp/kaps-bench-1", first)
				require.Empty(t, setup.skipReason(true), "a failed run spec does not skip the next one")
				return
			}
			require.ErrorContains(t, firstErr, tc.expected)
			require.Empty(t, first)
			t.Log("Testing: later run specs skip, naming the setup failure")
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
		t.Log("Testing: the stored error stays, so no run spec reads a half-written work dir")
		work, err := setup.ensure(func() (string, error) { t.Fatal("set up twice"); return "", nil })
		require.Empty(t, work)
		require.ErrorContains(t, err, "the kaps-bench setup did not finish")
	})
}

func TestInstallPrometheus(t *testing.T) {
	const crd = "customresourcedefinition.apiextensions.k8s.io/prometheuses.monitoring.coreos.com"
	tests := []struct {
		name     string
		kubectl  string
		helm     string
		installs bool
		expected []string
	}{
		{name: "no Prometheus on the tenant", installs: true},
		{name: "a Prometheus already on the tenant", kubectl: "echo " + crd},
		{
			name:     "kubectl cannot reach the tenant",
			kubectl:  "echo 'error: You must be logged in to the server (Unauthorized)' >&2; exit 1",
			expected: []string{"kubectl get crd prometheuses.monitoring.coreos.com --ignore-not-found -o name: exit status 1", "(Unauthorized)"},
		},
		{
			name:     "helm fails the install",
			helm:     "echo 'Error: INSTALLATION FAILED: context deadline exceeded' >&2; exit 1",
			installs: true,
			expected: []string{"helm install prometheus kube-prometheus-stack", "INSTALLATION FAILED"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: kubectl and helm stand-ins on PATH that record their arguments in the run dir")
			record := `printf '%s\n' "$@" > "${HOME}/${0##*/}.args"` + "\n"
			t.Setenv("PATH", writeTools(t, map[string]string{"kubectl": record + tc.kubectl, "helm": record + tc.helm}))
			run := &tenantToolRun{dir: t.TempDir()}
			args := func(tool string) []string {
				b, err := os.ReadFile(filepath.Join(run.dir, tool+".args"))
				require.NoError(t, err)
				return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
			}

			err := installPrometheus(t.Context(), run)
			t.Log("Testing: the tenant is asked for the Prometheus Operator's CRD first")
			require.Equal(t, []string{"get", "crd", "prometheuses.monitoring.coreos.com", "--ignore-not-found", "-o", "name"}, args("kubectl"))
			if tc.installs {
				values := filepath.Join(run.dir, "kube-prometheus-stack-values.yaml")
				t.Log("Testing: with no CRD, helm installs the release kaps-bench expects and never upgrades one")
				require.Equal(t, []string{
					"install", "prometheus", "kube-prometheus-stack",
					"--repo", "https://prometheus-community.github.io/helm-charts", "--version", "76.5.0",
					"--namespace", "monitoring", "--create-namespace",
					"--values", values,
					"--wait", "--timeout", "10m0s",
				}, args("helm"))
				written, readErr := os.ReadFile(values)
				require.NoError(t, readErr)
				require.Equal(t, kubePrometheusStackValues, written)
			} else {
				t.Log("Testing: helm is never run, so a Prometheus already there is left as it is")
				require.NoFileExists(t, filepath.Join(run.dir, "helm.args"))
			}
			if len(tc.expected) == 0 {
				require.NoError(t, err)
				return
			}
			t.Log("Testing: the error names the command and carries its output")
			for _, want := range tc.expected {
				require.ErrorContains(t, err, want)
			}
		})
	}
}

func TestKapsBenchTimeoutAndToken(t *testing.T) {
	t.Log("Testing: the token outlasts a run spec's own limit by five minutes")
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
		"summary.txt":           "1 run spec ran\n",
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
