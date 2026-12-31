// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2/types"
	"github.com/spf13/cobra"

	"github.com/dsx-ai-factory/nvke/release/internal/notify"
	"github.com/dsx-ai-factory/nvke/release/internal/notify/githubctx"
	"github.com/dsx-ai-factory/nvke/release/internal/notify/provider"
	"github.com/dsx-ai-factory/nvke/release/internal/notify/slack"
	"github.com/dsx-ai-factory/nvke/release/internal/notify/state"
	"github.com/dsx-ai-factory/nvke/release/internal/testgridpath"
	"github.com/dsx-ai-factory/nvke/release/pkg/qualification"
)

// Only the fields needed from kaps-bench v1 metadata. Never forward the
// environment, error text or measurements to Slack.
type performanceRun struct {
	ID                     string `json:"run_id"`
	Recipe, Engine, Status string
	Error                  string
	Published              map[string]int
	Prepare                struct {
		TeardownFailed int `json:"teardown_failed"`
	}
	FailureStage string `json:"failure_stage"`
	Started      string `json:"started_at"`
	Finished     string `json:"finished_at"`
	Verdict      struct {
		Result  string
		Failing []string
	}
	Kubernetes struct{ Version string }
	Env        struct {
		Resolved []struct{ Name, Value string }
	}
}

func performanceCmd() *cobra.Command {
	var stateDir, resultFile, reportFile string
	cmd := &cobra.Command{
		Use:   "performance ARCHIVE",
		Short: "Reply in the qualification thread for each kaps-bench run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			token, key := os.Getenv(tokenEnv), githubctx.StateKey(os.Getenv)
			if token == "" {
				warn(cmd, tokenEnv+" is not set, skipping performance notifications")
				return nil
			}
			if key == "" {
				warn(cmd, "missing state key, skipping performance notifications")
				return nil
			}
			cfg, err := notify.Load(defaultConfig)
			if err != nil {
				return err
			}
			f, err := os.Open(args[0])
			if errors.Is(err, os.ErrNotExist) {
				warn(cmd, "kaps-bench archive missing, skipping performance notifications")
				return nil
			}
			if err != nil {
				return err
			}
			defer f.Close()
			n := notify.Notifier{
				Config:    cfg,
				State:     state.File{Dir: stateDir},
				Providers: map[string]provider.Provider{"slack": &slack.Client{Token: token}},
				Secrets:   []string{token},
				ReplyOnly: true,
			}
			// Missing stream context costs only its labels and TestGrid link.
			result, err := qualification.LoadResult(resultFile)
			if err != nil {
				warn(cmd, "could not load qualification result, omitting stream context and TestGrid link")
				result = &qualification.Result{}
			}
			ctx := githubctx.Collect(os.Getenv)
			specs := recipeSpecs(cmd, reportFile)
			links := loadDashboards(cmd)
			return readPerformance(f, func(run performanceRun) {
				state := run.recipeState(specs)
				data := notify.Data{Context: ctx, Event: run.fields(result, state, links)}
				sent, err := n.Trigger(cmd.Context(), "qualification:performance-"+run.outcome(state), data, key)
				warnPerformanceDelivery(cmd, run.ID, sent, err, n.Secrets)
			}, func() { warn(cmd, "incomplete performance result due to invalid metadata") })
		},
	}
	cmd.Flags().StringVar(&stateDir, "state-dir", defaultStateAt, "directory with the saved Slack thread")
	cmd.Flags().StringVar(&reportFile, "report", "", "Ginkgo JSON report for recipe execution outcomes")
	cmd.Flags().StringVar(&resultFile, "result", "qualify-result.json", "qualification result for this stream")
	return cmd
}

var diagnosticURL = regexp.MustCompile(`(?i)https?://[^[:space:]]+`)

func warnPerformanceDelivery(cmd *cobra.Command, id string, sent notify.Result, err error, secrets []string) {
	if err == nil && sent.Posted > 0 {
		return
	}
	result := "performance result"
	if runDirectory.MatchString(id) {
		result += " for run " + id
	}
	if err == nil {
		warn(cmd, result+" produced no Slack posts")
		return
	}
	detail := notify.Redact(err.Error(), secrets)
	detail = diagnosticURL.ReplaceAllString(detail, "[redacted]")
	// Keep joined errors on one annotation line, including encoded line breaks.
	detail = strings.Join(strings.Fields(detail), " ")
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		detail = strings.ReplaceAll(detail, "%", "%25")
	}
	warn(cmd, "could not deliver "+result+": "+detail)
}

// kaps-bench v1 uses UUIDv7 directories, including for interrupted runs.
var runDirectory = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-7[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$`)

// Stream the archive without extracting any paths or loading measurements.
func readPerformance(src io.Reader, post func(performanceRun), invalid func()) error {
	gz, err := gzip.NewReader(src)
	if err != nil {
		return fmt.Errorf("cannot open kaps-bench archive: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	defer func() {
		for id, complete := range seen {
			if !complete {
				post(performanceRun{ID: id})
			}
		}
	}()
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("cannot read kaps-bench archive: %w", err)
		}
		id, file, ok := strings.Cut(strings.TrimPrefix(h.Name, "./"), "/")
		if !ok || id == "" || seen[id] {
			continue
		}
		if runDirectory.MatchString(id) {
			seen[id] = false
		}
		if h.Typeflag != tar.TypeReg || file != "metadata.json" {
			continue
		}
		seen[id] = true
		var run performanceRun
		raw, err := io.ReadAll(io.LimitReader(tr, 8<<20))
		if err != nil || h.Size > 8<<20 || json.Unmarshal(raw, &run) != nil {
			invalid()
			run = performanceRun{}
		}
		run.ID = cmp.Or(run.ID, id)
		post(run)
	}
}

// The first failure keeps its stage. kaps-bench appends later failures
// as "; stage: message" in the local document. Never print the message.
func (r performanceRun) failedAt(stage string) bool {
	if r.FailureStage == stage {
		return true
	}
	for part := range strings.SplitSeq(r.Error, "; ") {
		reason, ok := strings.CutPrefix(part, stage+": ")
		if !ok {
			continue
		}
		// The same separator introduces named KPI failures.
		if slices.Contains(r.Verdict.Failing, stage) && (strings.HasPrefix(reason, "missing: ") || strings.HasPrefix(reason, "invalid: ") || strings.HasPrefix(reason, "observed ")) {
			continue
		}
		return true
	}
	return false
}

// A command can fail after writing successful local metadata. Match its
// Ginkgo interval because the recipe path and metadata name may differ.
func recipeSpecs(cmd *cobra.Command, file string) []types.SpecReport {
	unavailable := func(reason string) []types.SpecReport {
		warn(cmd, "Ginkgo report "+reason+". Unconfirmed passes will be reported as incomplete")
		return nil
	}
	if file == "" {
		return unavailable("was not provided")
	}
	f, err := os.Open(file)
	if err != nil {
		return unavailable("could not be opened")
	}
	defer f.Close()
	var reports []struct {
		SpecReports []struct {
			LeafNodeText       string
			State              types.SpecState
			StartTime, EndTime time.Time
		}
	}
	dec := json.NewDecoder(f)
	if dec.Decode(&reports) != nil {
		return unavailable("could not be decoded")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return unavailable("contains trailing data")
	}
	if len(reports) == 0 {
		return unavailable("contains no suites")
	}
	var specs []types.SpecReport
	for _, spec := range reports[0].SpecReports {
		if strings.HasPrefix(spec.LeafNodeText, "runs kaps-bench recipe ") {
			specs = append(specs, types.SpecReport{State: spec.State, StartTime: spec.StartTime, EndTime: spec.EndTime})
		}
	}
	if len(specs) == 0 {
		return unavailable("contains no kaps-bench recipe specs")
	}
	return specs
}

func (r performanceRun) recipeState(specs []types.SpecReport) types.SpecState {
	start, _ := time.Parse(time.RFC3339Nano, r.Started)
	for _, spec := range specs {
		if !start.IsZero() && !start.Before(spec.StartTime) && start.Before(spec.EndTime) {
			return spec.State
		}
	}
	return types.SpecStateInvalid
}

func (r performanceRun) outcome(state types.SpecState) string {
	switch {
	case state.Is(types.SpecStateFailureStates):
		return "failed"
	case r.Prepare.TeardownFailed > 0 || r.failedAt("publish") || r.failedAt("teardown") || r.failedAt("canceled") || r.failedAt("preflight"):
		return "failed"
	// kaps-bench marks missing KPIs as failed even with --non-blocking.
	case r.FailureStage == "kpi_missing" && r.Verdict.Result == "incomplete":
		return "incomplete"
	case r.Status == "failed" || r.Verdict.Result == "fail":
		return "failed"
	case state == types.SpecStatePassed && r.Status == "success" && r.Verdict.Result == "pass":
		return "passed"
	default:
		return "incomplete"
	}
}

func (r performanceRun) fields(result *qualification.Result, state types.SpecState, links performanceDashboards) map[string]string {
	stream := result.Status.Combination.Stream
	var lines []string
	add := func(label, value string) {
		if value != "" {
			lines = append(lines, label+" · "+strings.Join(strings.Fields(value), " "))
		}
	}
	add("NVKE", result.Spec.Version)
	add("Kubernetes", cmp.Or(r.Kubernetes.Version, stream.Capabilities["kube"]))
	add("Recipe", r.Recipe)
	if r.outcome(state) == "failed" {
		add("Failure stage", r.FailureStage)
	}
	for _, v := range r.Env.Resolved {
		if v.Name == "NODE_COUNT" {
			if count, err := strconv.Atoi(v.Value); err == nil && count > 0 {
				add("Workers", strconv.Itoa(count))
			}
			break
		}
	}
	start, _ := time.Parse(time.RFC3339Nano, r.Started)
	end, _ := time.Parse(time.RFC3339Nano, r.Finished)
	window := !start.IsZero() && end.After(start)
	if window {
		add("Duration", end.Sub(start).Round(time.Second).String())
	}
	add("Run ID", r.ID)
	if r.failedAt("publish") {
		lines = append(lines, "Dashboard publication failed. Results may be unavailable.")
	}
	fields := map[string]string{"details": strings.Join(lines, "\n"), "grid_url": "", "kpi_url": "", "metrics_url": ""}
	if u := links.grid; u.Host != "" && stream.Result != qualification.ResultErrored && stream.Suite != "" {
		group := cmp.Or(stream.Parameters.TestGridGroup, result.Spec.Subject)
		fields["grid_url"] = u.JoinPath("dashboard-groups", group, group+"-"+stream.Name, "tabs", testgridpath.SuiteSlug(stream.Suite)).String()
	}
	if r.ID == "" {
		return fields
	}
	if u := links.kpi; u.Host != "" && r.Published["evaluate"] > 0 && slices.Contains([]string{"pass", "fail", "incomplete"}, r.Verdict.Result) {
		q := u.Query()
		q.Set("var-kpi_run_id", r.ID)
		if window {
			// Keep the dashboard's 90 days of history relative to this run.
			q.Set("from", strconv.FormatInt(start.AddDate(0, 0, -90).UnixMilli(), 10))
			q.Set("to", strconv.FormatInt(end.Add(time.Minute).UnixMilli(), 10))
		}
		if r.Recipe != "" {
			q.Set("var-recipe", r.Recipe)
		}
		u.RawQuery = q.Encode()
		fields["kpi_url"] = u.String()
	}
	if u := links.metrics; u.Host != "" && r.Engine == "kube-burner" && (r.Published[r.Engine] > 0 || r.Published["collect-prometheus"] > 0) {
		q := u.Query()
		q.Set("var-run_id", r.ID)
		if r.Recipe != "" {
			q.Set("var-recipe", r.Recipe)
		}
		if window {
			q.Set("from", strconv.FormatInt(start.Add(-time.Minute).UnixMilli(), 10))
			q.Set("to", strconv.FormatInt(end.Add(time.Minute).UnixMilli(), 10))
		}
		u.RawQuery = q.Encode()
		fields["metrics_url"] = u.String()
	}
	// A process interrupted during upload can leave local counts on disk.
	if state != types.SpecStatePassed && !r.failedAt("publish") && (fields["kpi_url"] != "" || fields["metrics_url"] != "") {
		fields["details"] += "\nDashboard publication unconfirmed. Results may be incomplete."
	}
	return fields
}

type performanceDashboards struct {
	grid, kpi, metrics url.URL
}

func loadDashboards(cmd *cobra.Command) performanceDashboards {
	load := func(name string) url.URL {
		raw := os.Getenv(name)
		if raw == "" {
			return url.URL{}
		}
		if u := dashboard(name, raw); u != nil {
			return *u
		}
		warn(cmd, "invalid "+name+", omitting dashboard link")
		return url.URL{}
	}
	return performanceDashboards{
		grid:    load("TESTGRID_BASE_URL"),
		kpi:     load("KAPS_KPI_DASHBOARD_URL"),
		metrics: load("KAPS_METRICS_DASHBOARD_URL"),
	}
}

// Keep malformed or credential-bearing configuration out of Slack and logs.
func dashboard(name, raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(raw, "<>|# \\") {
		return nil
	}
	if name == "TESTGRID_BASE_URL" && u.EscapedPath() != "" && u.EscapedPath() != "/" {
		return nil
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(raw) > 1024 {
		return nil
	}
	if u.Port() != "" {
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return nil
		}
	}
	if len(q) > 0 {
		_, err := strconv.ParseUint(q.Get("orgId"), 10, 32)
		if err != nil || len(q) != 1 || len(q["orgId"]) != 1 || name == "TESTGRID_BASE_URL" {
			return nil
		}
	}
	return u
}
