// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Command teardown removes what a bootstrap e2e run leaves on the host. The
// EXIT trap in e2e/bootstrap/run.sh runs it, and it is safe to run by hand
// against a host a crashed run left dirty.
//
//	teardown run     remove everything this run owns
//	teardown plan    list the steps run would execute, and remove nothing
//
// plan inspects nothing, so it reports what would be attempted rather than
// what is present. It covers a run.sh run; run-nico.sh keeps its own EXIT trap.
//
// NVKECTL_E2E_KEEP=1 turns `run` into `plan`, so one variable keeps a finished
// cluster and the kubeconfig that reaches it.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/dsx-ai-factory/nvke/cli/e2e/bootstrap/teardown"
)

func main() {
	var (
		files  = flag.String("scratch-files", "", "comma-separated files to remove last")
		dirs   = flag.String("scratch-dirs", "", "comma-separated directories to remove last")
		simPID = flag.String("sim-pidfile", "", "nico-sim PID file; its directory is a per-run temporary path")
		keep   = flag.Bool("keep", os.Getenv("NVKECTL_E2E_KEEP") == "1", "remove nothing; list the steps that would run")
	)
	flag.Parse()

	if flag.NArg() != 1 || (flag.Arg(0) != "run" && flag.Arg(0) != "plan") {
		fmt.Fprintln(os.Stderr, "usage: teardown [flags] <run|plan>")
		flag.PrintDefaults()
		os.Exit(2)
	}
	teardownEnabled := flag.Arg(0) == "run" && !*keep

	logf := func(format string, args ...any) { slog.Info(fmt.Sprintf(format, args...)) }
	cfg := teardown.DefaultConfig().WithScratch(split(*files), split(*dirs))
	cfg.SimPIDFile = *simPID
	plan := teardown.New(cfg).
		WithLogger(logf).
		WithTeardown(teardownEnabled).
		WithDefaults().
		Build()

	// Teardown failures are reported, never fatal: the shell this replaces
	// ignored every one, and a leaked resource must not turn a passing run red.
	// The next run's preflight is what refuses to start on a dirty host.
	if err := plan.Run(context.Background()); err != nil {
		slog.Warn("teardown left something behind", "err", err)
	}
}

func split(csv string) []string {
	if strings.TrimSpace(csv) == "" {
		return nil
	}
	return strings.Split(csv, ",")
}
