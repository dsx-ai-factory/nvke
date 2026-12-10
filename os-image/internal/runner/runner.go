// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package runner runs external programs behind an interface, so that code
// driving a tool such as reprepro or gpg takes its side effects through Runner
// and its tests substitute Func.
package runner

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"time"
)

// waitDelay bounds how long Run waits, once ctx is done or the program has
// exited, for a child of the program that still holds stdout or stderr open.
const waitDelay = time.Second

// Cmd is one program invocation.
type Cmd struct {
	// Name is the program, looked up in PATH unless it contains a separator.
	Name string
	Args []string
	// Env is the program's whole environment. Nil runs it with the current
	// process environment; non-nil, even empty, replaces that environment.
	Env []string
	// Dir is the working directory. Empty runs it in the current directory.
	Dir string
	// Stdin is fed to the program exactly. Nil gives it no input.
	Stdin []byte
}

// Runner runs a program and returns what it wrote to stdout.
type Runner interface {
	Run(ctx context.Context, c Cmd) ([]byte, error)
}

// Exec is the Runner that starts real processes with os/exec.
type Exec struct{}

// Func is a Runner made from a function, for tests.
type Func func(ctx context.Context, c Cmd) ([]byte, error)

var (
	_ Runner = Exec{}
	_ Runner = Func(nil)
)

// Run calls f.
func (f Func) Run(ctx context.Context, c Cmd) ([]byte, error) {
	return f(ctx, c)
}

// Run runs c and returns its stdout, also when it fails. Stderr goes into the
// error only. It logs the program and its arguments at debug level, never Env
// or Stdin.
//
// A program that is not on PATH gives an error for which errors.Is(err,
// exec.ErrNotFound) holds. A non-zero exit gives an error that names the
// program, carries its trimmed stderr and unwraps to *exec.ExitError. When ctx
// is done first, Run kills the program and returns an error that wraps
// ctx.Err() and does not unwrap to *exec.ExitError, so a caller can tell
// cancellation from a refusal.
func (Exec) Run(ctx context.Context, c Cmd) ([]byte, error) {
	slog.DebugContext(ctx, "running program", "program", c.Name, "args", c.Args)

	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Env = c.Env
	cmd.Dir = c.Dir
	if c.Stdin != nil {
		cmd.Stdin = bytes.NewReader(c.Stdin)
	}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = waitDelay

	err := cmd.Run()
	switch {
	case err == nil:
		return stdout.Bytes(), nil
	case ctx.Err() != nil:
		return stdout.Bytes(), fmt.Errorf("running %s: %w", c.Name, ctx.Err())
	}
	if msg := strings.TrimSpace(stderr.String()); msg != "" {
		return stdout.Bytes(), fmt.Errorf("running %s: %w: %s", c.Name, err, msg)
	}
	return stdout.Bytes(), fmt.Errorf("running %s: %w", c.Name, err)
}
