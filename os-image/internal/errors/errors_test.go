// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package errors

import (
	stderrors "errors"
	"fmt"
	"testing"
)

// TestExitCodeContract snapshots the published Code to exit-status map. Every
// code appears once, statuses are distinct and banded, and a change to any
// integer fails here because callers branch on it.
func TestExitCodeContract(t *testing.T) {
	snapshot := map[Code]int{
		CodeInternal:         1,
		CodeUsage:            2,
		CodeUnsupported:      10,
		CodeInput:            11,
		CodeUnavailable:      30,
		CodeTimeout:          31,
		CodeRepository:       40,
		CodeLockStale:        41,
		CodeSnapshotExpired:  42,
		CodeLockUnresolvable: 43,
		CodeLockSchema:       44,
		CodeInputMoved:       45,
		CodeLockConflict:     46,
		CodeChecksum:         47,
		CodeInputMissing:     48,
	}
	if len(AllCodes) != len(snapshot) || len(exitCodes) != len(snapshot) {
		t.Fatalf("AllCodes=%d exitCodes=%d snapshot=%d; add a new code to all three", len(AllCodes), len(exitCodes), len(snapshot))
	}
	seenCode := map[Code]bool{}
	seenStatus := map[int]Code{}
	for _, c := range AllCodes {
		if seenCode[c] {
			t.Errorf("%s appears twice in AllCodes", c)
		}
		seenCode[c] = true
		got := ExitCode(New(c, "x"))
		if got != snapshot[c] {
			t.Errorf("%s exits %d, snapshot says %d", c, got, snapshot[c])
		}
		if prev, dup := seenStatus[got]; dup {
			t.Errorf("exit status %d used by both %s and %s", got, prev, c)
		}
		seenStatus[got] = c
		inBand := got <= 3 || (got >= 10 && got <= 59)
		if got == 0 || !inBand {
			t.Errorf("%s exits %d, outside every band", c, got)
		}
	}
}

func TestExitCode(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, 0},
		{"coded", New(CodeUsage, "x"), 2},
		{"wrapped coded", fmt.Errorf("outer: %w", New(CodeUnsupported, "y")), 10},
		{"plain", stderrors.New("boom"), 1},
		{"unmapped code", &Error{Code: "NVKE-OS-E-NOPE"}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExitCode(tc.err); got != tc.want {
				t.Errorf("ExitCode = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestRetryable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"timeout", New(CodeTimeout, "x"), true},
		{"unavailable", New(CodeUnavailable, "x"), true},
		{"wrapped timeout", fmt.Errorf("outer: %w", New(CodeTimeout, "x")), true},
		{"usage", New(CodeUsage, "x"), false},
		{"internal", New(CodeInternal, "x"), false},
		{"input", New(CodeInput, "x"), false},
		{"repository", New(CodeRepository, "x"), false},
		{"plain", stderrors.New("boom"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Retryable(tc.err); got != tc.want {
				t.Errorf("Retryable = %v, want %v", got, tc.want)
			}
		})
	}
}
