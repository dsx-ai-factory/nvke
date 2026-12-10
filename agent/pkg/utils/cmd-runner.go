// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package utils

import (
	"bytes"
	"context"
	"io"
	"log"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/dsx-ai-factory/nvke/agent/internal/redact"
)

type CommandRunner interface {
	Run(name string, args []string, opts *CommandOptions) ([]byte, error)
	RunSplitOutput(name string, args []string, opts *CommandOptions) (CommandOutput, error)
	RunDetached(name string, args []string, opts *CommandOptions) error
}

type CommandOutput struct {
	Stdout []byte
	Stderr []byte
}

func GetHostname() string {
	hostname, err := os.Hostname()
	if err != nil {
		return ""
	}
	return hostname
}

type CommandOptions struct {
	Env    []string
	Dir    string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// Context, when set, kills the command's process group once the context is
	// done: the command and every process it started that is still in the group.
	// A process that left the group isn't killed; once the command has exited,
	// the Run methods stop waiting for its output after commandWaitDelay.
	Context context.Context //nolint:containedctx // per-call option, not kept past the call
}

// commandWaitDelay bounds how long the Run methods wait for a command's output
// after the command has exited or been killed, while another process still
// holds it open.
const commandWaitDelay = 10 * time.Second

// command builds the exec.Cmd for name. With opts.Context set, the command runs
// in its own process group, and a done context kills the whole group: killing
// only the command would leave its children running and holding its output,
// which the Run methods wait for.
func command(name string, args []string, opts *CommandOptions) *exec.Cmd {
	if opts == nil || opts.Context == nil {
		return exec.Command(name, args...)
	}
	cmd := exec.CommandContext(opts.Context, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = commandWaitDelay
	return cmd
}

type ExecRunner struct{}

/*
func (r *ExecRunner) Run(name string, args []string, opts *CommandOptions) ([]byte, error) {
	log.Printf("attempting to run command: name=%s, args=%s\n", name, args)

	cmd := exec.Command("chmod +x", name)
	if opts != nil {
		if opts.Env != nil {
			cmd.Env = opts.Env
		}
		if opts.Dir != "" {
			cmd.Dir = opts.Dir
		}
		if opts.Stdin != nil {
			cmd.Stdin = opts.Stdin
		}
	}

	cmd = exec.Command(name, args...)
	return cmd.CombinedOutput()
}
*/

func (r *ExecRunner) Run(name string, args []string, opts *CommandOptions) ([]byte, error) {
	log.Printf("attempting to run command: name=%s, args=%v\n", name, redact.Args(args))
	log.Printf("cmd CommandOptions: %v\n", opts)

	cmd := command(name, args, opts)
	if opts != nil {
		if opts.Env != nil {
			cmd.Env = opts.Env
		}
		if opts.Dir != "" {
			cmd.Dir = opts.Dir
		}
		if opts.Stdin != nil {
			if stdin, ok := opts.Stdin.(interface {
				Read(p []byte) (n int, err error)
			}); ok {
				cmd.Stdin = stdin
			}
		}
	}

	return cmd.CombinedOutput()
}

func (r *ExecRunner) RunSplitOutput(name string, args []string, opts *CommandOptions) (CommandOutput, error) {
	log.Printf("attempting to run command: name=%s, args=%v\n", name, redact.Args(args))
	log.Printf("cmd CommandOptions: %v\n", opts)

	cmd := command(name, args, opts)
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if opts != nil {
		if opts.Env != nil {
			cmd.Env = opts.Env
		}
		if opts.Dir != "" {
			cmd.Dir = opts.Dir
		}
		if opts.Stdin != nil {
			if stdin, ok := opts.Stdin.(interface {
				Read(p []byte) (n int, err error)
			}); ok {
				cmd.Stdin = stdin
			}
		}
	}

	err := cmd.Run()
	return CommandOutput{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}, err
}

func (r *ExecRunner) RunDetached(name string, args []string, opts *CommandOptions) error {
	log.Printf("starting detached command: name=%s, args=%s\n", name, redact.Args(args))

	cmd := command(name, args, opts)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	if opts != nil {
		if opts.Env != nil {
			cmd.Env = opts.Env
		}
		if opts.Dir != "" {
			cmd.Dir = opts.Dir
		}
		if opts.Stdin != nil {
			cmd.Stdin = opts.Stdin
		}
		if opts.Stdout != nil {
			cmd.Stdout = opts.Stdout
		}
		if opts.Stderr != nil {
			cmd.Stderr = opts.Stderr
		}
	} else {
		// Default to discarding output if none provided
		cmd.Stdout = nil
		cmd.Stderr = nil
	}

	if err := cmd.Start(); err != nil { // <- does NOT wait
		return err
	}
	// A command started with a context needs a Wait: until one returns, the
	// goroutine that watches the context stays blocked.
	if opts != nil && opts.Context != nil {
		go func() { _ = cmd.Wait() }()
	}
	return nil
}

// ResolvePython returns the path to a working Python interpreter,
// preferring "python3" over "python". Many systems (e.g. Ubuntu 22.04+)
// only ship python3 and do not provide an unversioned "python" symlink.
func ResolvePython() string {
	if p, err := exec.LookPath("python3"); err == nil {
		return p
	}
	if p, err := exec.LookPath("python"); err == nil {
		return p
	}
	// Fall back to "python3" and let the caller handle the exec error.
	return "python3"
}
