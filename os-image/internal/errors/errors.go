// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package errors defines nvke-os's coded errors. It follows NVKR's coded-error
// and exit-code contract (NVKR ADR-03): every failure a user can hit carries a
// stable Code, and each Code maps to one distinct, banded process exit status.
// Callers such as NVKR or a CI job branch on the integer, so a published
// status never changes meaning. New codes take the next free integer in their
// band. The shell's 126-165 range is avoided.
//
//	Band   Purpose                                   Allocated
//	0-3    Semantic (non-error)                      success 0, internal 1, usage 2
//	10-19  Input / preflight                         unsupported 10, input 11
//	20-29  Build / verify                            (none yet)
//	30-31  Retryable / transient                     unavailable 30, timeout 31
//	32-39  Reserved                                  (none yet)
//	40-59  Release / repository                      repository 40, lock-stale 41,
//	                                                 snapshot-expired 42, lock-unresolvable 43,
//	                                                 lock-schema 44, input-moved 45,
//	                                                 lock-conflict 46, input-missing 48
package errors

import (
	"errors"
	"fmt"
)

// Code is a stable, documented error identifier.
type Code string

const (
	// CodeInternal is an unexpected internal failure.
	CodeInternal Code = "NVKE-OS-E-INTERNAL"
	// CodeUsage is invalid command-line usage.
	CodeUsage Code = "NVKE-OS-E-USAGE"
	// CodeUnsupported is a verb or option this build does not implement yet.
	CodeUnsupported Code = "NVKE-OS-E-UNSUPPORTED"
	// CodeInput is input the run cannot use, such as a file it cannot read or
	// a program the host lacks. Retrying unchanged fails the same way.
	CodeInput Code = "NVKE-OS-E-INPUT"
	// CodeUnavailable is a dependency that is down or unreachable; retrying
	// may succeed.
	CodeUnavailable Code = "NVKE-OS-E-UNAVAILABLE"
	// CodeTimeout is a run that was cancelled or ran out of time; retrying may
	// succeed.
	CodeTimeout Code = "NVKE-OS-E-TIMEOUT"
	// CodeRepository is a failure building, signing or writing an apt
	// repository from input that was accepted.
	CodeRepository Code = "NVKE-OS-E-REPOSITORY"
	// CodeLockStale is a committed lock that no longer matches its spec or a
	// fresh resolution.
	CodeLockStale Code = "NVKE-OS-E-LOCK-STALE"
	// CodeSnapshotExpired is a snapshot the archive no longer serves.
	CodeSnapshotExpired Code = "NVKE-OS-E-SNAPSHOT-EXPIRED"
	// CodeLockUnresolvable is a request apt cannot satisfy.
	CodeLockUnresolvable Code = "NVKE-OS-E-LOCK-UNRESOLVABLE"
	// CodeLockSchema is a malformed lock, or one of an unknown major version.
	CodeLockSchema Code = "NVKE-OS-E-LOCK-SCHEMA"
	// CodeInputMoved is a pinned input that no longer matches its pin.
	CodeInputMoved Code = "NVKE-OS-E-INPUT-MOVED"
	// CodeLockConflict is a package resolved two ways, or a name two sources
	// provide that the spec does not settle.
	CodeLockConflict Code = "NVKE-OS-E-LOCK-CONFLICT"
	// CodeChecksum is a deb whose size or sha256 is not the lock's.
	CodeChecksum Code = "NVKE-OS-E-CHECKSUM"
	// CodeInputMissing is a spec input that is not on disk.
	CodeInputMissing Code = "NVKE-OS-E-INPUT-MISSING"
)

// exitCodes is the frozen Code to exit-status map. TestExitCodeContract
// snapshots it.
var exitCodes = map[Code]int{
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

// retryable marks the codes a caller may retry unchanged.
var retryable = map[Code]bool{CodeUnavailable: true, CodeTimeout: true}

// AllCodes lists every declared Code in exit-status order. Go cannot enumerate
// a const block, so a new Code is added here as well as to exitCodes.
var AllCodes = []Code{
	CodeInternal, CodeUsage, CodeUnsupported, CodeInput, CodeUnavailable, CodeTimeout,
	CodeRepository, CodeLockStale, CodeSnapshotExpired, CodeLockUnresolvable, CodeLockSchema,
	CodeInputMoved, CodeLockConflict, CodeChecksum, CodeInputMissing,
}

// Error is a coded, wrappable error.
type Error struct {
	Code Code
	Msg  string
	Err  error
}

func (e *Error) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("[%s] %s: %v", e.Code, e.Msg, e.Err)
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Msg)
}

func (e *Error) Unwrap() error { return e.Err }

// New builds a coded error with a formatted message.
func New(code Code, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// Wrap builds a coded error carrying an underlying cause.
func Wrap(code Code, cause error, format string, args ...any) *Error {
	return &Error{Code: code, Msg: fmt.Sprintf(format, args...), Err: cause}
}

// ExitCode returns the process exit status for err: 0 for nil, the mapped
// status for a coded error, and 1 for anything else.
func ExitCode(err error) int {
	if err == nil {
		return 0
	}
	var e *Error
	if errors.As(err, &e) {
		if code, ok := exitCodes[e.Code]; ok {
			return code
		}
	}
	return 1
}

// Retryable reports whether err carries a code a caller may retry unchanged.
func Retryable(err error) bool {
	var e *Error
	return errors.As(err, &e) && retryable[e.Code]
}
