// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package extcmd builds and runs external programs.
//
// A Command is one program with its arguments, environment, working directory and output.
// The typed commands, such as Kubectl and Kind, hold the arguments of each operation of a program.
// They run through a RunFunc: RunOnHost, which uses a Command, or the fake of a test.
package extcmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"
)

// outputWait bounds the wait for the output of a command that Run has stopped waiting for.
const outputWait = time.Second

// Command is an external program with its arguments, environment and output.
type Command struct {
	name       string
	args       []string
	dir        string
	env        []string
	dropEnv    func(name string) bool
	output     io.Writer
	stderrOnly bool
	stopGroup  bool
	groupGrace time.Duration
}

// New returns a command that runs the program name with args.
func New(name string, args ...string) *Command {
	return &Command{name: name, args: slices.Clone(args)}
}

// Args appends arguments.
func (c *Command) Args(args ...string) *Command {
	c.args = append(c.args, args...)
	return c
}

// Dir sets the working directory.
func (c *Command) Dir(dir string) *Command {
	c.dir = dir
	return c
}

// Env sets a variable on top of the inherited environment.
func (c *Command) Env(name, value string) *Command {
	c.env = append(c.env, name+"="+value)
	return c
}

// DropEnv removes the inherited variables that drop reports.
func (c *Command) DropEnv(drop func(name string) bool) *Command {
	c.dropEnv = drop
	return c
}

// OutputTo sends stdout and stderr to w. Run discards them when w is nil.
func (c *Command) OutputTo(w io.Writer) *Command {
	c.output, c.stderrOnly = w, false
	return c
}

// StderrTo sends stderr to w. Run discards stdout.
func (c *Command) StderrTo(w io.Writer) *Command {
	c.output, c.stderrOnly = w, true
	return c
}

// StopGroupOnCancel runs the command in its own process group. On cancellation
// the group gets SIGTERM, and SIGKILL once grace has passed.
func (c *Command) StopGroupOnCancel(grace time.Duration) *Command {
	c.stopGroup, c.groupGrace = true, grace
	return c
}

// Run runs the command. After the command stops, Run waits at most one second
// for the writer to take the remaining output and fails past that.
func (c *Command) Run(ctx context.Context) error {
	cmd := c.build(ctx)
	cmd.WaitDelay = outputWait
	var err error
	// The child writes straight to a file. Any other writer gets a copy with a bounded wait.
	if _, isFile := c.output.(*os.File); isFile || c.output == nil {
		c.setOutput(cmd, c.output)
		err = cmd.Run()
	} else {
		err = c.runWithCopiedOutput(cmd)
	}
	if err != nil {
		return errors.Join(ctx.Err(), err)
	}
	return nil
}

// CombinedOutput runs the command and returns its stdout and stderr, also on failure.
func (c *Command) CombinedOutput(ctx context.Context) (string, error) {
	out, err := c.build(ctx).CombinedOutput()
	return string(out), err
}

// build returns the exec.Cmd of the command and logs the command line at debug level.
// The log handler masks credentials; the environment is not logged.
func (c *Command) build(ctx context.Context) *exec.Cmd {
	slog.DebugContext(ctx, "running external program", "program", c.name, "args", strings.Join(c.args, " "), "dir", c.dir)
	cmd := exec.CommandContext(ctx, c.name, c.args...)
	cmd.Dir = c.dir
	if c.dropEnv != nil || len(c.env) > 0 {
		cmd.Env = cmd.Environ()
		if c.dropEnv != nil {
			cmd.Env = slices.DeleteFunc(cmd.Env, func(entry string) bool {
				name, _, _ := strings.Cut(entry, "=")
				return c.dropEnv(name)
			})
		}
		cmd.Env = append(cmd.Env, c.env...)
	}
	if c.stopGroup {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return stopProcessGroup(cmd.Process.Pid, c.groupGrace) }
	}
	return cmd
}

func (c *Command) setOutput(cmd *exec.Cmd, w io.Writer) {
	cmd.Stderr = w
	if !c.stderrOnly {
		cmd.Stdout = w
	}
}

// runWithCopiedOutput runs cmd and copies its output to the writer. It waits for the copy
// for cmd.WaitDelay after cmd exits, so a writer that blocks cannot hold a cancelled command.
func (c *Command) runWithCopiedOutput(cmd *exec.Cmd) error {
	output, childOutput, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create output pipe: %w", err)
	}
	defer output.Close()
	c.setOutput(cmd, childOutput)
	err = cmd.Start()
	_ = childOutput.Close()
	if err != nil {
		return err
	}
	copied := make(chan error, 1)
	go func() {
		_, err := io.Copy(c.output, output)
		copied <- err
		if err != nil {
			// Keep reading after a failed write. A closed pipe would stop the command partway.
			_, _ = io.Copy(io.Discard, output)
		}
	}()
	err = cmd.Wait()
	select {
	case copyErr := <-copied:
		return errors.Join(err, copyErr)
	case <-time.After(cmd.WaitDelay):
		return errors.Join(err, fmt.Errorf("copy of %s output did not finish within %s of the command stopping", c.name, cmd.WaitDelay))
	}
}

func stopProcessGroup(pid int, grace time.Duration) error {
	if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	err := syscall.Kill(-pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
