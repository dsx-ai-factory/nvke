// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onsi/ginkgo/v2/types"

	"github.com/dsx-ai-factory/nvke/release/internal/notify"
	"github.com/dsx-ai-factory/nvke/release/pkg/qualification"
)

func TestPerformanceArchive(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, entry := range []struct{ name, body string }{
		{"one/measurements/metadata.json", "{}"},
		{"one/metadata.json", `{"run_id":"one","status":"success","verdict":{"result":"pass"},"engine":"kube-burner","published":{"kube-burner":3,"evaluate":1},"recipe":"scale/test","started_at":"2026-01-01T00:00:00Z","finished_at":"2026-01-01T00:05:00Z","env":{"resolved":[{"name":"NODE_COUNT","value":"50"},{"name":"OTHER","value":"private"}]}}`},
		{"two/metadata.json", "{"},
		{"three/metadata.json", `{"status":"success","verdict":{"result":"fail"}}`},
		{"four/metadata.json", `{"status":"failed","failure_stage":"publish","published":{"evaluate":0},"verdict":{"result":"pass"}}`},
		{"five/metadata.json", `{"status":"failed","failure_stage":"kpi_missing","verdict":{"result":"incomplete"}}`},
		{"six/metadata.json", `{"status":"success"}`},
		{"seven/metadata.json", `{"status":"failed","failure_stage":"kpi_missing","published":{"evaluate":2},"verdict":{"result":"incomplete"},"error":"kpi_missing: checks; publish: private"}`},
		{"eight/metadata.json", `{"status":"failed","failure_stage":"kpi_missing","verdict":{"result":"incomplete"},"prepare":{"teardown_failed":1}}`},
		{"nine/metadata.json", `{"status":"failed","failure_stage":"preflight","engine":"kube-burner"}`},
		{"019abcde-0000-7000-8000-123456789abc/measurements/data.jsonl", "{}"},
		{"019abcde-0000-7000-8000-123456789abc/measurements/other.jsonl", "{}"},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: entry.name, Size: int64(len(entry.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(entry.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	var runs []performanceRun
	bad := 0
	if err := readPerformance(&buf, func(r performanceRun) { runs = append(runs, r) }, func() { bad++ }); err != nil {
		t.Fatal(err)
	}
	if len(runs) != 10 || bad != 1 {
		t.Fatalf("got %d runs, %d invalid", len(runs), bad)
	}
	cfg, err := notify.Load(shipped)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("KAPS_KPI_DASHBOARD_URL", "https://example.org/d/detail?orgId=2")
	t.Setenv("KAPS_METRICS_DASHBOARD_URL", "https://example.org/d/report?orgId=2")
	t.Setenv("TESTGRID_BASE_URL", "https://grid.example.org")
	result := &qualification.Result{}
	result.Spec.Version = "v1"
	stream := &result.Status.Combination.Stream
	stream.Suite = "NVKE E2E Suite"
	stream.Name = "forge-1.37"
	stream.Parameters.TestGridGroup = "scale"
	report := filepath.Join(t.TempDir(), "report.json")
	const spec = `[{"SpecReports":[
 {"LeafNodeText":"other test","State":"failed","StartTime":"2025-12-31T23:59:00Z","EndTime":"2026-01-01T00:06:00Z"},
 {"LeafNodeText":"runs kaps-bench recipe scale/test","State":"passed","StartTime":"2025-12-31T23:59:00Z","EndTime":"2026-01-01T00:06:00Z"},
 {"LeafNodeText":"runs kaps-bench recipe scale/other","State":"failed","StartTime":"2026-01-01T00:07:00Z","EndTime":"2026-01-01T00:10:00Z"}
 ]}]`
	if err := os.WriteFile(report, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	var warnings bytes.Buffer
	cmd := performanceCmd()
	cmd.SetErr(&warnings)
	cmd.SetOut(&warnings)
	specs := recipeSpecs(cmd, report)
	links := loadDashboards(cmd)
	if warnings.Len() != 0 {
		t.Fatalf("unexpected warning: %s", warnings.String())
	}
	late := runs[0]
	late.Started = "2026-01-01T00:08:00Z"
	if late.outcome(late.recipeState(specs)) != "failed" || runs[0].outcome(runs[0].recipeState(nil)) != "incomplete" {
		t.Fatal("unconfirmed command reported a pass")
	}
	if !strings.Contains(late.fields(result, late.recipeState(specs), links)["details"], "publication unconfirmed") {
		t.Error("no warning for an interrupted upload")
	}
	preflight := runs[4]
	preflight.Error = "kpi_missing: checks; preflight: write report"
	if preflight.outcome(preflight.recipeState(specs)) != "failed" {
		t.Fatal("missed secondary preflight failure")
	}
	for i, want := range []string{"passed", "incomplete", "failed", "failed", "incomplete", "incomplete", "failed", "failed", "failed", "incomplete"} {
		r := runs[i]
		matches := cfg.Match("qualification:performance-" + r.outcome(r.recipeState(specs)))
		if len(matches) != 1 {
			t.Fatalf("unexpected matches for %s", r.ID)
		}
		fields := r.fields(result, r.recipeState(specs), links)
		msg, err := notify.Render(matches[0].Notification, notify.Data{Context: map[string]string{"run_url": "https://example.org/run", "run_number": "42", "run_attempt": "2"}, Event: fields})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(msg.Title, want) || strings.Contains(msg.Body, "var-kpi_run_id="+r.ID) != (i == 0 || i == 6) || !strings.Contains(msg.Body, "https://grid.example.org/dashboard-groups/scale/scale-forge-1.37/tabs/nvke-e2e-suite") || strings.Contains(msg.Body, "private") {
			t.Errorf("%s: %+v", r.ID, msg)
		}
		if want == "failed" && r.FailureStage != "" {
			if !strings.Contains(msg.Body, "Failure stage · "+r.FailureStage+"\n") {
				t.Errorf("%s: missing failure stage in %q", r.ID, msg.Body)
			}
		} else if strings.Contains(msg.Body, "Failure stage") {
			t.Errorf("%s: unexpected failure stage in %q", r.ID, msg.Body)
		}
		if i == 0 {
			for _, fragment := range []string{"Workers · 50", "Duration · 5m0s", "NVKE · v1", "var-recipe=scale%2Ftest", "<https://example.org/run/attempts/2|GitHub Run #42>"} {
				if !strings.Contains(msg.Body, fragment) {
					t.Errorf("missing %q in %s", fragment, msg.Body)
				}
			}
			kpi, err := url.Parse(fields["kpi_url"])
			if err != nil || kpi.Query().Get("from") != "1759449600000" || kpi.Query().Get("to") != "1767225960000" || strings.Contains(msg.Body, "unconfirmed") {
				t.Errorf("unexpected result %s", msg.Body)
			}
			link, err := url.Parse(fields["metrics_url"])
			if err != nil {
				t.Fatal(err)
			}
			q := link.Query()
			if q.Get("orgId") != "2" || q.Get("var-run_id") != "one" || q.Get("from") != "1767225540000" || q.Get("to") != "1767225960000" {
				t.Errorf("bad report query %v", q)
			}
		} else if fields["metrics_url"] != "" {
			t.Error("unexpected engine link")
		}
		if (i == 3 || i == 6) && !strings.Contains(msg.Body, "publication failed") {
			t.Error("no publication warning")
		}
	}
}

func TestOptionalPerformanceLinks(t *testing.T) {
	r := performanceRun{ID: "run", Engine: "kube-burner", Started: "invalid", Published: map[string]int{"kube-burner": 1, "evaluate": 1}}
	r.Verdict.Result = "pass"
	result := &qualification.Result{}
	t.Setenv("TESTGRID_BASE_URL", "https://grid.example.org")
	t.Setenv("KAPS_METRICS_DASHBOARD_URL", "https://example.org/report")
	var warnings bytes.Buffer
	cmd := performanceCmd()
	cmd.SetOut(&warnings)
	cmd.SetErr(&warnings)
	for _, bad := range []string{"", "http://example.org", "https://user:pass@example.org", "https://example.org/bad|link", "https://example.org/?token=abc", "https://example.org/%xy", "https:///missing", "https://example.org:99999", "https://example.org/?orgId=bad"} {
		t.Setenv("KAPS_KPI_DASHBOARD_URL", bad)
		warnings.Reset()
		fields := r.fields(result, r.recipeState(nil), loadDashboards(cmd))
		if bad == "" {
			if warnings.Len() != 0 {
				t.Errorf("unset dashboard warned: %q", warnings.String())
			}
		} else if strings.Count(warnings.String(), "KAPS_KPI_DASHBOARD_URL") != 1 || strings.Contains(warnings.String(), bad) {
			t.Errorf("unexpected warning: %q", warnings.String())
		}
		if fields["grid_url"] != "" || fields["kpi_url"] != "" || fields["metrics_url"] != "https://example.org/report?var-run_id=run" {
			t.Errorf("unexpected links %v", fields)
		}
	}
	t.Setenv("KAPS_KPI_DASHBOARD_URL", "")
	t.Setenv("TESTGRID_BASE_URL", "https://grid.example.org/dashboard-groups/private")
	warnings.Reset()
	links := loadDashboards(cmd)
	if links.grid.Host != "" || !strings.Contains(warnings.String(), "TESTGRID_BASE_URL") || strings.Contains(warnings.String(), "private") {
		t.Fatalf("expected a redacted warning for a TestGrid dashboard path, got %q", warnings.String())
	}
	t.Setenv("TESTGRID_BASE_URL", "https://grid.example.org/")
	if loadDashboards(cmd).grid.Host != "grid.example.org" {
		t.Error("rejected TestGrid origin with trailing slash")
	}
	t.Setenv("KAPS_METRICS_DASHBOARD_URL", "")
	cfg, err := notify.Load(shipped)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := notify.Render(cfg.Match("qualification:performance-incomplete")[0].Notification, notify.Data{Context: map[string]string{"run_url": "https://example.org/run", "run_number": "1", "run_attempt": ""}, Event: r.fields(result, r.recipeState(nil), loadDashboards(cmd))})
	if err != nil || msg.Body != "Run ID · run\n<https://example.org/run|GitHub Run #1>" {
		t.Fatalf("missing fallback: %q, %v", msg.Body, err)
	}
}

func TestMissingRecipeSpecsWarnOnce(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")
	for _, tc := range []struct{ name, body, want string }{
		{"omitted", "", "not provided"},
		{"missing", "", "could not be opened"},
		{"malformed", "private data", "could not be decoded"},
		{"trailing", "[] private data", "trailing data"},
		{"empty", "[]", "no suites"},
		{"unrelated", `[{"SpecReports":[{"LeafNodeText":"other test"}]}]`, "no kaps-bench recipe specs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := ""
			if tc.name != "omitted" {
				path = filepath.Join(t.TempDir(), "private-report.json")
			}
			if tc.body != "" {
				if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var out bytes.Buffer
			cmd := performanceCmd()
			cmd.SetOut(&out)
			specs := recipeSpecs(cmd, path)
			if len(specs) != 0 || strings.Count(out.String(), "\n") != 1 || !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), "private") {
				t.Fatalf("unexpected specs or warning: %v %q", specs, out.String())
			}
		})
	}
}

func TestPerformanceDeliveryWarnings(t *testing.T) {
	t.Setenv("GITHUB_ACTIONS", "true")
	const id = "019abcde-0000-7000-8000-123456789abc"
	var out bytes.Buffer
	cmd := performanceCmd()
	cmd.SetOut(&out)
	warnPerformanceDelivery(cmd, id, notify.Result{Posted: 1}, nil, nil)
	if out.Len() != 0 {
		t.Fatalf("success warned: %q", out.String())
	}
	warnPerformanceDelivery(cmd, id, notify.Result{}, nil, nil)
	if !strings.Contains(out.String(), "performance result for run "+id+" produced no Slack posts") {
		t.Fatalf("unexpected zero-post warning: %q", out.String())
	}
	out.Reset()
	err := errors.Join(errors.New("invalid_auth: private-key"), errors.New("xoxb-private\r\nhttps://private.example/test %0Aextra"))
	warnPerformanceDelivery(cmd, id, notify.Result{}, err, []string{"private-key"})
	got := out.String()
	if strings.Count(got, "\n") != 1 || strings.ContainsAny(got, "\r") || strings.Contains(got, "private") || strings.Contains(got, "%0A") || !strings.Contains(got, "could not deliver performance result for run "+id+": invalid_auth") {
		t.Fatalf("unexpected delivery warning: %q", got)
	}
}

func TestPerformanceStageNamedLikeCheck(t *testing.T) {
	r := performanceRun{Status: "failed", FailureStage: "kpi_missing", Error: "kpi_missing: 2 of 2 checks failed: latency: missing: no samples; publish: missing: no samples"}
	r.Verdict.Result = "incomplete"
	r.Verdict.Failing = []string{"latency", "publish"}
	if r.failedAt("publish") || r.outcome(r.recipeState(nil)) != "incomplete" {
		t.Error("KPI named publish reported as an upload failure")
	}
	r.Error += "; publish: upload failed"
	if !r.failedAt("publish") || r.outcome(r.recipeState(nil)) != "failed" {
		t.Error("missed subsequent upload failure")
	}
}

func TestPerformanceOutcome(t *testing.T) {
	for _, tc := range []struct {
		state                 types.SpecState
		status, verdict, want string
	}{
		{types.SpecStatePassed, "success", "pass", "passed"},
		{types.SpecStatePassed, "success", "incomplete", "incomplete"},
		{types.SpecStatePassed, "success", "", "incomplete"},
		{types.SpecStatePassed, "", "pass", "incomplete"},
		{types.SpecStateInterrupted, "success", "pass", "failed"},
	} {
		r := performanceRun{Status: tc.status}
		r.Verdict.Result = tc.verdict
		if got := r.outcome(tc.state); got != tc.want {
			t.Errorf("state %v, status %q, verdict %q: got %s, want %s", tc.state, tc.status, tc.verdict, got, tc.want)
		}
	}
}

func TestPerformanceArchiveErrors(t *testing.T) {
	if err := readPerformance(strings.NewReader("invalid gzip"), nil, nil); !errors.Is(err, gzip.ErrHeader) {
		t.Errorf("expected gzip header error, got %v", err)
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write([]byte("short tar header")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := readPerformance(&buf, nil, nil); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("expected truncated tar error, got %v", err)
	}
}

func TestPerformanceInputWarnings(t *testing.T) {
	t.Chdir("../../..")
	t.Setenv("GITHUB_REF_TYPE", "")
	t.Setenv("GITHUB_RUN_ID", "")
	dir := t.TempDir()
	archive := filepath.Join(dir, "private.tar.gz")
	check := func(token, key, want string) {
		t.Helper()
		t.Setenv(tokenEnv, token)
		t.Setenv("NOTIFY_STATE_KEY", key)
		out, err := run(t, "performance", archive, "--result", filepath.Join(dir, "private.json"), "--state-dir", dir)
		if err != nil || !strings.Contains(out, want) || strings.Contains(out, "private") {
			t.Fatalf("expected %q, got %q, %v", want, out, err)
		}
	}
	check("", "key", tokenEnv)
	check("private-token", "", "missing state key")
	check("private-token", "key", "archive missing")
	var buf bytes.Buffer
	if err := gzip.NewWriter(&buf).Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archive, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	check("private-token", "key", "could not load qualification result")
}
