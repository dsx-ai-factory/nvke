// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Command teardown removes what a bootstrap e2e run leaves on the host. The
// EXIT trap in e2e/bootstrap/run.sh runs it, and it is safe to run by hand
// against a host a crashed run left dirty.
//
//	teardown run     remove everything this run owns
//	teardown plan    list the steps run would execute, and remove nothing
//
// NVKECTL_E2E_KEEP=1, or -keep, is not plan: it keeps the cluster and what
// reaches it, and still removes the credential material the run generated.
//
// plan inspects nothing, so it reports what would be attempted rather than
// what is present. It covers a run.sh run; run-nico.sh keeps its own EXIT trap.
//
// NVKECTL_E2E_KEEP=1 keeps a finished cluster and the kubeconfig that reaches
// it, so one variable governs whether a run is inspectable afterwards.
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
		files       = flag.String("scratch-files", "", "comma-separated files to remove last")
		dirs        = flag.String("scratch-dirs", "", "comma-separated directories to remove last")
		secretFiles = flag.String("secret-files", "", "comma-separated files holding credential material; removed even with -keep")
		secretDirs  = flag.String("secret-dirs", "", "comma-separated directories holding credential material; removed even with -keep")
		simPID      = flag.String("sim-pidfile", "", "nico-sim PID file; its directory is a per-run temporary path")
		keep        = flag.Bool("keep", os.Getenv("NVKECTL_E2E_KEEP") == "1", "remove nothing but credential material; list the steps that would run")
	)
	flag.Parse()

	if flag.NArg() != 1 || (flag.Arg(0) != "run" && flag.Arg(0) != "plan") {
		fmt.Fprintln(os.Stderr, "usage: teardown [flags] <run|plan>")
		flag.PrintDefaults()
		os.Exit(2)
	}
	dryRun := flag.Arg(0) == "plan"
	teardownEnabled := !dryRun && !*keep

	// The iptables and `ip` steps need root, and a container CLI reached over a
	// root-owned socket does too. Without it those steps fail one by one and
	// the command still exits 0, which reads as a clean host while the cluster
	// and the rules are still there. Refuse up front instead.
	if teardownEnabled && os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "teardown run needs root for the iptables and `ip` steps; re-run under sudo, or use `plan`")
		os.Exit(1)
	}

	logf := func(format string, args ...any) { slog.Info(fmt.Sprintf(format, args...)) }
	cfg := teardown.DefaultConfig().
		WithScratch(split(*files), split(*dirs)).
		WithSecrets(split(*secretFiles), split(*secretDirs))
	// A run names the paths it owns. Given none, this is the manual sweep, so
	// it takes the suite's fixed paths instead.
	if cfg.ScratchFiles == nil && cfg.ScratchDirs == nil && cfg.SecretFiles == nil && cfg.SecretDirs == nil {
		cfg = cfg.WithSuiteScratch()
	}
	cfg.SimPIDFile = *simPID
	plan := teardown.New(cfg).
		WithLogger(logf).
		WithTeardown(teardownEnabled).
		WithDryRun(dryRun).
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
