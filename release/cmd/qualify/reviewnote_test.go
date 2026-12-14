// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Shaped as kaps-insight v0.4.0 writes them, from its review golden files.
const (
	insightFailedJUnit = `<?xml version="1.0" encoding="UTF-8"?>
<testsuites name="kaps-insight review" tests="4" failures="1" errors="0" skipped="1">
  <testsuite name="cluster-density-v2" tests="4" failures="1" errors="0" skipped="1" timestamp="2026-11-01T00:00:00+00:00">
    <properties>
      <property name="run_id" value="01a2c0de-0000-7000-8000-000000000001" />
      <property name="verdict" value="fail" />
    </properties>
    <testcase classname="cluster-density-v2" name="api-success-ratio">
      <system-out>breach at warning severity, which doesn't fail the run: measured 0.95 ratio, limit &gt;= 1 ratio</system-out>
    </testcase>
    <testcase classname="cluster-density-v2" name="gpu-alloc-p99">
      <skipped message="skipped: no value, limit &lt;= 100 s" />
    </testcase>
    <testcase classname="cluster-density-v2" name="pod-ready-p99">
      <failure type="breach" message="measured 12300 ms, limit &lt;= 10000 ms; 2350 ms over, 23.5% past the limit">measured 12300 ms, limit &lt;= 10000 ms; 2350 ms over, 23.5% past the limit
component: kube-scheduler
Pod ready latency, p99. Rises with scheduler and kubelet load.</failure>
    </testcase>
    <testcase classname="cluster-density-v2" name="run" />
  </testsuite>
</testsuites>
`
	insightIncompleteJUnit = `<?xml version="1.0" encoding="UTF-8"?>
<testsuites name="kaps-insight review" tests="3" failures="0" errors="2" skipped="0">
  <testsuite name="cd2" tests="3" failures="0" errors="2" skipped="0" timestamp="2026-11-01T00:00:00+00:00">
    <properties>
      <property name="run_id" value="01a2c0de-0000-7000-8000-000000000002" />
      <property name="verdict" value="incomplete" />
    </properties>
    <testcase classname="cd2" name="etcd-fsync-p99">
      <error type="invalid" message="no value (field p99 is absent), limit &lt;= 100 s">no value (field p99 is absent), limit &lt;= 100 s</error>
    </testcase>
    <testcase classname="cd2" name="pod-ready-p99">
      <error type="missing" message="no value (no document matches), limit &lt;= 100 s">no value (no document matches), limit &lt;= 100 s</error>
    </testcase>
    <testcase classname="cd2" name="run" />
  </testsuite>
</testsuites>
`
	insightPassedJUnit = `<?xml version="1.0" encoding="UTF-8"?>
<testsuites name="kaps-insight review" tests="2" failures="0" errors="0" skipped="0">
  <testsuite name="cd2" tests="2" failures="0" errors="0" skipped="0" timestamp="2026-11-01T00:00:00+00:00">
    <properties>
      <property name="run_id" value="01a2c0de-0000-7000-8000-000000000003" />
      <property name="verdict" value="pass" />
    </properties>
    <testcase classname="cd2" name="pod-ready-p99" />
    <testcase classname="cd2" name="run" />
  </testsuite>
</testsuites>
`
	insightRunFailedJUnit = `<?xml version="1.0" encoding="UTF-8"?>
<testsuites name="kaps-insight review" tests="1" failures="0" errors="1" skipped="0">
  <testsuite name="cd2" tests="1" failures="0" errors="1" skipped="0" timestamp="2026-11-01T00:00:00+00:00">
    <properties>
      <property name="run_id" value="01a2c0de-0000-7000-8000-000000000004" />
      <property name="verdict" value="none" />
    </properties>
    <testcase classname="cd2" name="run">
      <error type="run" message="the run failed at deploy">kubectl apply timed out</error>
    </testcase>
  </testsuite>
</testsuites>
`
	insightVerdictOnlyJUnit = `<testsuites><testsuite name="cd2">
  <properties><property name="verdict" value="incomplete" /></properties>
  <testcase classname="cd2" name="pod-ready-p99" />
  <testcase classname="cd2" name="run">
    <error type="verdict" message="the verdict is incomplete, but no check testcase fails">the verdict is incomplete, but no check testcase fails</error>
  </testcase>
</testsuite></testsuites>
`
	insightExplained = `{
  "prompt_version": "explain-1",
  "model": "claude-opus-5-5",
  "checks": [
    {
      "name": "pod-ready-p99",
      "explanation": {
        "call": "likely",
        "summary": "The scheduler change in abc1234 adds a list call per node, e.g. on every bind.\nIt grows with the node count.",
        "suspects": [{"commit": "abc1234", "files": ["sched.go"], "mechanism": "a list per bind"}],
        "evidence": [], "other_explanations": [], "how_to_confirm": [], "coverage": "full"
      }
    }
  ],
  "notes": []
}
`
	insightNotExplained = `{"checks": [{"name": "pod-ready-p99", "no_explanation": "INFERENCE_KEY is not set, so no model was asked"}]}`
)

// writeReview writes a review folder named id under dir with files, by name.
func writeReview(t *testing.T, dir, id string, files map[string]string) {
	t.Helper()
	at := filepath.Join(dir, id)
	if err := os.MkdirAll(at, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(at, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func runReviewNote(t *testing.T, dir string) (stdout, stderr string) {
	t.Helper()
	cmd := reviewNoteCmd()
	var out, errs bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errs)
	cmd.SetArgs([]string{dir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("review-note: %v\n%s", err, errs.String())
	}
	return out.String(), errs.String()
}

func TestReviewNote(t *testing.T) {
	for _, tc := range []struct {
		name    string
		reviews map[string]map[string]string
		want    string
	}{
		{
			name:    "a review that passed calls for no note",
			reviews: map[string]map[string]string{"run-1": {"junit.xml": insightPassedJUnit}},
		},
		{
			name: "a failed check with its hypothesis, cut to one sentence",
			reviews: map[string]map[string]string{
				"run-1": {"junit.xml": insightFailedJUnit, "explanations.json": insightExplained},
			},
			want: "verdict=fail\n" +
				"recipes=`cluster-density-v2`\n" +
				"failed=`pod-ready-p99`: measured 12300 ms, limit <= 10000 ms; 2350 ms over, 23.5% past the limit\n" +
				"hypothesis=`pod-ready-p99` (likely): The scheduler change in abc1234 adds a list call per node, e.g. on every bind.\n",
		},
		{
			name: "a failed check no model explained",
			reviews: map[string]map[string]string{
				"run-1": {"junit.xml": insightFailedJUnit, "explanations.json": insightNotExplained},
			},
			want: "verdict=fail\n" +
				"recipes=`cluster-density-v2`\n" +
				"failed=`pod-ready-p99`: measured 12300 ms, limit <= 10000 ms; 2350 ms over, 23.5% past the limit\n" +
				"hypothesis=\n",
		},
		{
			name:    "an incomplete verdict, with no explanations.json",
			reviews: map[string]map[string]string{"run-1": {"junit.xml": insightIncompleteJUnit}},
			want: "verdict=incomplete\n" +
				"recipes=`cd2`\n" +
				"failed=`etcd-fsync-p99`: no value (field p99 is absent), limit <= 100 s · `pod-ready-p99`: no value (no document matches), limit <= 100 s\n" +
				"hypothesis=\n",
		},
		{
			name:    "a run that failed outside its KPIs",
			reviews: map[string]map[string]string{"run-1": {"junit.xml": insightRunFailedJUnit}},
			want: "verdict=run failed\n" +
				"recipes=`cd2`\n" +
				"failed=`run`: the run failed at deploy\n" +
				"hypothesis=\n",
		},
		{
			name: "a run that failed outranks an incomplete verdict",
			reviews: map[string]map[string]string{
				"run-1": {"junit.xml": insightIncompleteJUnit},
				"run-2": {"junit.xml": insightRunFailedJUnit},
			},
			want: "verdict=run failed\n" +
				"recipes=`cd2`\n" +
				"failed=`etcd-fsync-p99` of `cd2`: no value (field p99 is absent), limit <= 100 s · " +
				"`pod-ready-p99` of `cd2`: no value (no document matches), limit <= 100 s · " +
				"`run` of `cd2`: the run failed at deploy\n" +
				"hypothesis=\n",
		},
		{
			name:    "an incomplete verdict that only the run's testcase shows",
			reviews: map[string]map[string]string{"run-1": {"junit.xml": insightVerdictOnlyJUnit}},
			want: "verdict=incomplete\n" +
				"recipes=`cd2`\n" +
				"failed=`run`: the verdict is incomplete, but no check testcase fails\n" +
				"hypothesis=\n",
		},
		{
			name: "several runs name their recipe, and fail outranks incomplete",
			reviews: map[string]map[string]string{
				"run-1": {"junit.xml": insightIncompleteJUnit},
				"run-2": {"junit.xml": insightPassedJUnit},
				"run-3": {"junit.xml": insightFailedJUnit, "explanations.json": insightExplained},
			},
			want: "verdict=fail\n" +
				"recipes=`cd2`, `cluster-density-v2`\n" +
				"failed=`etcd-fsync-p99` of `cd2`: no value (field p99 is absent), limit <= 100 s · " +
				"`pod-ready-p99` of `cd2`: no value (no document matches), limit <= 100 s · " +
				"`pod-ready-p99` of `cluster-density-v2`: measured 12300 ms, limit <= 10000 ms; 2350 ms over, 23.5% past the limit\n" +
				"hypothesis=`pod-ready-p99` of `cluster-density-v2` (likely): The scheduler change in abc1234 adds a list call per node, e.g. on every bind.\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for id, files := range tc.reviews {
				writeReview(t, dir, id, files)
			}
			got, stderr := runReviewNote(t, dir)
			if got != tc.want {
				t.Errorf("note:\n%s\nwant:\n%s", got, tc.want)
			}
			if stderr != "" {
				t.Errorf("stderr = %q, want nothing", stderr)
			}
		})
	}
}

func TestReviewNoteListsFiveChecksAndCountsTheRest(t *testing.T) {
	var cases strings.Builder
	for i := 1; i <= 7; i++ {
		fmt.Fprintf(&cases, `<testcase classname="cd2" name="check-%d"><failure type="breach" message="miss %d"/></testcase>`, i, i)
	}
	junit := `<testsuites><testsuite name="cd2"><properties><property name="verdict" value="fail"/></properties>` +
		cases.String() + `</testsuite></testsuites>`
	dir := t.TempDir()
	writeReview(t, dir, "run-1", map[string]string{"junit.xml": junit})
	got, _ := runReviewNote(t, dir)
	want := "failed=`check-1`: miss 1 · `check-2`: miss 2 · `check-3`: miss 3 · `check-4`: miss 4 · `check-5`: miss 5 · and 2 more\n"
	if !strings.Contains(got, want) {
		t.Errorf("note:\n%s\nwant the line %q", got, want)
	}
}

func TestReviewNoteCutsALongFailure(t *testing.T) {
	long := strings.Repeat("x", 3*noteCall)
	junit := `<testsuites><testsuite name="cd2"><properties><property name="verdict" value="none"/></properties>` +
		`<testcase classname="cd2" name="run"><error type="run" message="` + long + `"/></testcase></testsuite></testsuites>`
	dir := t.TempDir()
	writeReview(t, dir, "run-1", map[string]string{"junit.xml": junit})
	got, _ := runReviewNote(t, dir)
	if want := "failed=`run`: " + long[:noteCall-1] + "…\n"; !strings.Contains(got, want) {
		t.Errorf("note:\n%s\nwant the failure cut to %d characters", got, noteCall)
	}
}

// Every value stays on one line, whatever the run or the model wrote, so none
// can add a key of its own to $GITHUB_OUTPUT or the notify data.
func TestReviewNoteKeepsEachValueOnOneLine(t *testing.T) {
	junit := strings.Replace(insightFailedJUnit, `name="pod-ready-p99">`, "name=\"pod-ready&#10;stream=evil\">", 1)
	junit = strings.Replace(junit, `message="measured 12300 ms`, `message="first&#10;verdict=pass&#10;measured 12300 ms`, 1)
	explained := strings.Replace(insightExplained, `"name": "pod-ready-p99"`, `"name": "pod-ready\nstream=evil"`, 1)
	explained = strings.Replace(explained, `"call": "likely"`, `"call": "likely\nverdict=pass"`, 1)
	dir := t.TempDir()
	writeReview(t, dir, "run-1", map[string]string{"junit.xml": junit, "explanations.json": explained})
	got, _ := runReviewNote(t, dir)
	lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("note has %d lines, want 4:\n%s", len(lines), got)
	}
	for i, key := range []string{"verdict=", "recipes=", "failed=", "hypothesis="} {
		if !strings.HasPrefix(lines[i], key) {
			t.Errorf("line %d = %q, want it to start %q", i+1, lines[i], key)
		}
	}
}

func TestReviewNoteLeavesOutWhatItCannotRead(t *testing.T) {
	t.Run("no folder of reviews", func(t *testing.T) {
		got, stderr := runReviewNote(t, filepath.Join(t.TempDir(), "kaps-insight"))
		if got != "" || stderr != "" {
			t.Errorf("stdout = %q, stderr = %q, want neither", got, stderr)
		}
	})
	t.Run("a junit.xml that does not parse, beside one that does", func(t *testing.T) {
		dir := t.TempDir()
		writeReview(t, dir, "broken-run", map[string]string{"junit.xml": "<testsuites"})
		writeReview(t, dir, "failed-run", map[string]string{"junit.xml": insightFailedJUnit})
		got, stderr := runReviewNote(t, dir)
		if !strings.HasPrefix(got, "verdict=fail\n") {
			t.Errorf("note = %q, want the failed run's", got)
		}
		if !strings.Contains(stderr, "review broken-run left out of the note") {
			t.Errorf("stderr = %q, want broken-run named", stderr)
		}
	})
	t.Run("an explanations.json that does not parse", func(t *testing.T) {
		dir := t.TempDir()
		writeReview(t, dir, "failed-run", map[string]string{"junit.xml": insightFailedJUnit, "explanations.json": "{"})
		got, stderr := runReviewNote(t, dir)
		if !strings.HasSuffix(got, "hypothesis=\n") || !strings.Contains(got, "failed=`pod-ready-p99`") {
			t.Errorf("note = %q, want the failed check and no hypothesis", got)
		}
		if !strings.Contains(stderr, "review failed-run has no hypothesis in the note") {
			t.Errorf("stderr = %q, want failed-run named", stderr)
		}
	})
}

func TestFirstSentence(t *testing.T) {
	long := strings.Repeat("word ", 60)
	for _, tc := range []struct{ in, want string }{
		{"One. Two.", "One."},
		{"Up 20%! Then down.", "Up 20%!"},
		{"Is it the cache? 3 runs say so.", "Is it the cache?"},
		{"See e.g. The scheduler. Then more.", "See e.g. The scheduler."},
		{"Ticket No. 5 moved it. Then more.", "Ticket No. 5 moved it."},
		{"Version 1.2 regressed. Then more.", "Version 1.2 regressed."},
		{"Ends lower. then goes on.", "Ends lower. then goes on."},
		{"Split\nacross   lines. Then more.", "Split across lines."},
		{long, strings.TrimSpace(long[:noteCall-1]) + "…"},
	} {
		if got := firstSentence(tc.in); got != tc.want {
			t.Errorf("firstSentence(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
