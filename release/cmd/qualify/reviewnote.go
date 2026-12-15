// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

// As kaps-insight's own Slack note: at most noteChecks failing checks, and each
// hypothesis cut to its first sentence of at most noteCall characters.
const (
	noteChecks = 5
	noteCall   = 240
)

// noteAbbreviations end with a period that does not end a sentence.
var noteAbbreviations = []string{"e.g.", "i.e.", "vs.", "ca.", "cf.", "approx.", "No.", "no."}

func reviewNoteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "review-note DIR",
		Short: "Print the Slack note's values for the kaps-insight reviews in DIR",
		Long: `Print the Slack note's values for the kaps-insight reviews in DIR, as the
key=value lines $GITHUB_OUTPUT reads: verdict, recipes, failed and hypothesis.

DIR holds a folder per kaps-bench run with kaps-insight's junit.xml, and
explanations.json for a run with a failed check, as qualify-e2e.sh kaps-insight
leaves them. A run calls for a note when a testcase in its junit.xml fails or
errors. Nothing is printed when no run does, or DIR does not exist. A review
that cannot be read is reported on stderr and left out. Every value is one line.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			note, err := reviewNote(args[0], cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			_, err = io.WriteString(cmd.OutOrStdout(), note)
			return err
		},
	}
}

// reviewedRun is what one review says about a run that calls for a note.
type reviewedRun struct {
	recipe, verdict string
	// ranFailed is whether the run itself failed, outside its KPIs.
	ranFailed  bool
	failing    []noteItem
	hypotheses []noteItem
}

// noteItem is one check and what is said of it.
type noteItem struct{ check, text string }

// insightExplanations is the part of kaps-insight's explanations.json a note reads.
type insightExplanations struct {
	Checks []struct {
		Name        string `json:"name"`
		Explanation *struct {
			Call    string `json:"call"`
			Summary string `json:"summary"`
		} `json:"explanation"`
	} `json:"checks"`
}

// reviewNote is the note's values for the reviews in dir, or "" when none calls for one.
func reviewNote(dir string, warn io.Writer) (string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the reviews: %w", err)
	}
	var runs []reviewedRun
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		run, err := readReview(filepath.Join(dir, e.Name()), warn)
		if err != nil {
			fmt.Fprintf(warn, "review %s left out of the note: %v\n", e.Name(), err)
			continue
		}
		if len(run.failing) > 0 {
			runs = append(runs, run)
		}
	}
	if len(runs) == 0 {
		return "", nil
	}

	several := len(runs) > 1
	verdict, recipes := "", []string{}
	var failed, hypotheses []string
	for _, r := range runs {
		verdict = worseTitle(verdict, r.title())
		if recipe := noteCode(r.recipe); !contains(recipes, recipe) {
			recipes = append(recipes, recipe)
		}
		for _, f := range r.failing {
			failed = append(failed, r.label(f.check, several)+": "+cutNote(oneLine(f.text)))
		}
		for _, h := range r.hypotheses {
			hypotheses = append(hypotheses, r.label(h.check, several)+" "+oneLine(h.text))
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "verdict=%s\n", verdict)
	fmt.Fprintf(&b, "recipes=%s\n", strings.Join(recipes, ", "))
	fmt.Fprintf(&b, "failed=%s\n", noteList(failed))
	fmt.Fprintf(&b, "hypothesis=%s\n", noteList(hypotheses))
	return b.String(), nil
}

// readReview reads the review in dir: its failing testcases, and the hypothesis
// for each that has one. A missing explanations.json means no hypotheses, and
// one that cannot be read is reported and does the same.
func readReview(dir string, warn io.Writer) (reviewedRun, error) {
	suites, err := loadJUnit(filepath.Join(dir, "junit.xml"))
	if err != nil {
		return reviewedRun{}, err
	}
	if len(suites.TestSuites) == 0 {
		return reviewedRun{}, errors.New("junit.xml has no testsuite")
	}
	suite := suites.TestSuites[0]
	run := reviewedRun{recipe: suite.Name, verdict: suite.Properties.WithName("verdict")}
	for _, c := range suite.TestCases {
		switch {
		case c.Failure != nil:
			run.failing = append(run.failing, noteItem{c.Name, c.Failure.Message})
		case c.Error != nil:
			run.failing = append(run.failing, noteItem{c.Name, c.Error.Message})
			// kaps-insight's own testcase, which errors as type run when the run failed.
			run.ranFailed = run.ranFailed || (c.Name == "run" && c.Error.Type == "run")
		}
	}
	if len(run.failing) == 0 {
		return run, nil
	}

	b, err := os.ReadFile(filepath.Join(dir, "explanations.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return run, nil
	}
	var found insightExplanations
	if err == nil {
		err = json.Unmarshal(b, &found)
	}
	if err != nil {
		fmt.Fprintf(warn, "review %s has no hypothesis in the note: %v\n", filepath.Base(dir), err)
		return run, nil
	}
	for _, c := range found.Checks {
		if c.Explanation != nil && c.Explanation.Summary != "" {
			text := "(" + oneLine(c.Explanation.Call) + "): " + firstSentence(c.Explanation.Summary)
			run.hypotheses = append(run.hypotheses, noteItem{c.Name, text})
		}
	}
	return run, nil
}

// label names a check, with its recipe when the note covers more than one run.
func (r reviewedRun) label(check string, several bool) string {
	if several {
		return noteCode(check) + " of " + noteCode(r.recipe)
	}
	return noteCode(check)
}

// title is the run's word for the note's title. A run that calls for a note
// and whose verdict is neither fail nor incomplete failed outside its KPIs.
func (r reviewedRun) title() string {
	switch {
	case r.verdict == "fail":
		return "fail"
	case r.ranFailed || r.verdict != "incomplete":
		return "run failed"
	}
	return "incomplete"
}

// worseTitle is the worse of two titles: fail, then run failed, then incomplete.
func worseTitle(a, b string) string {
	for _, t := range []string{"fail", "run failed", "incomplete"} {
		if a == t || b == t {
			return t
		}
	}
	return b
}

// noteList joins items on one line, the first noteChecks of them, and counts the rest.
func noteList(items []string) string {
	if len(items) > noteChecks {
		items = append(items[:noteChecks:noteChecks], fmt.Sprintf("and %d more", len(items)-noteChecks))
	}
	return strings.Join(items, " · ")
}

// noteCode is s as a one-line code span with no backtick to end it early.
func noteCode(s string) string {
	return "`" + strings.ReplaceAll(oneLine(s), "`", "'") + "`"
}

// oneLine is s with every run of whitespace, line breaks included, one space.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// firstSentence is s's first sentence, cut to noteCall characters. A sentence
// ends at . ! or ? before a space and a capital or a digit, and not after one
// of noteAbbreviations.
func firstSentence(s string) string {
	s = oneLine(s)
	for i := 0; i+2 < len(s); i++ {
		if !strings.ContainsRune(".!?", rune(s[i])) || s[i+1] != ' ' {
			continue
		}
		if next := s[i+2]; (next < 'A' || next > 'Z') && (next < '0' || next > '9') {
			continue
		}
		if abbreviated(s[:i+1]) {
			continue
		}
		s = s[:i+1]
		break
	}
	return cutNote(s)
}

// cutNote is s cut to noteCall characters, with an ellipsis when it was.
func cutNote(s string) string {
	if r := []rune(s); len(r) > noteCall {
		return strings.TrimRightFunc(string(r[:noteCall-1]), unicode.IsSpace) + "…"
	}
	return s
}

// abbreviated is whether head ends with one of noteAbbreviations as a word of its own.
func abbreviated(head string) bool {
	for _, a := range noteAbbreviations {
		if !strings.HasSuffix(head, a) {
			continue
		}
		start := len(head) - len(a)
		if start == 0 {
			return true
		}
		if prev, _ := utf8.DecodeLastRuneInString(head[:start]); !unicode.IsLetter(prev) && !unicode.IsDigit(prev) && prev != '_' {
			return true
		}
	}
	return false
}
