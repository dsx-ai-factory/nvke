// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package teardown

import (
	"os"
	"strings"

	"github.com/dsx-ai-factory/nvke/cli/e2e/bootstrap/substrate"
)

// Config names what a run owns, which is all a step needs to find it. Fields
// with an NVKECTL_E2E_* equivalent default from the environment, so a plan
// built on a host that ran the suite finds the same resources the suite did.
// The scratch paths are per-run temporary directories, so they have no default
// and the caller passes them.
type Config struct {
	// Network is the fake nodes' network. Its bridge carries the forward rules
	// and the SPIRE VIP, and is derived from this name rather than stored. It
	// is the only bridge named: a rule's other end may be a bridge a recreated
	// network has since replaced.
	Network string
	// BootstrapCluster is the Kind cluster `bootstrap site` is told to keep, so
	// this suite owns its removal. One left behind trips the next run's stage 2.
	BootstrapCluster string

	// BGPContainer is the FRR speaker kube-vip peers with.
	BGPContainer string

	// SimLabel selects the worker containers nico-sim started.
	SimLabel string
	// SimPIDFile holds the nico-sim process ID.
	SimPIDFile string

	// SpireVIP is the address added to the node bridge, without a prefix length.
	SpireVIP string
	// ControlPlaneVIP, when set, means the run added a same-bridge forward rule
	// and a host route for it.
	ControlPlaneVIP string

	// ScratchFiles and ScratchDirs are removed last.
	ScratchFiles []string
	ScratchDirs  []string

	// Substrate describes the fake node containers. Keep is ignored: whether
	// anything is removed is the plan's decision, injected through
	// Builder.WithTeardown, so one switch governs every step.
	Substrate substrate.Config
}

// suiteScratchFiles are the suite's fixed scratch paths, relative to the cli
// module, so `make -C cli teardown` leaves a clean slate rather than only
// removing containers. A run passes its own temporary paths as well; removing
// a path twice, or one that was never created, is not an error.
//
// The bootstrap log is the one that matters beyond tidiness: run.sh greps it to
// decide the bootstrap cluster is up, so one left by an earlier run makes the
// next run attach to a cluster that does not exist yet.
var suiteScratchFiles = []string{
	"e2e/bootstrap/.bootstrap.log",
	"e2e/bootstrap/.bootstrap-go-test.log",
	"e2e/bootstrap/.bootstrap-nico.log",
	"e2e/bootstrap/.bootstrap-nico-go-test.log",
	"e2e/bootstrap/.bootstrap-known-secrets.json",
	"e2e/bootstrap/.etcd-encryption-key.json",
	"e2e/bootstrap/.tenant.kubeconfig",
	"e2e/bootstrap/.hosts.csv",
	"e2e/bootstrap/.sitespec.rendered.yaml",
	"e2e/bootstrap/.sitespec.nico.rendered.yaml",
}

// suiteScratchDirs are the suite's fixed scratch directories, as above.
var suiteScratchDirs = []string{
	"e2e/bootstrap/.bgp",
	"e2e/bootstrap/.bgp-nico",
}

// DefaultConfig reads the run's identity from the environment, matching the
// defaults run.sh and substrate.DefaultConfig use.
func DefaultConfig() Config {
	return Config{
		ScratchFiles:     append([]string(nil), suiteScratchFiles...),
		ScratchDirs:      append([]string(nil), suiteScratchDirs...),
		Network:          envOr("NVKECTL_E2E_NETWORK", "nvkectl-e2e-nodes"),
		BootstrapCluster: envOr("NVKECTL_BOOTSTRAP_CLUSTER_NAME", "nvkectl-bootstrap"),
		BGPContainer:     envOr("NVKECTL_E2E_BGP_CONTAINER", "nvkectl-e2e-bgp"),
		SimLabel:         envOr("NVKECTL_E2E_SIM_LABEL", "nvidia.com/nico-containers.managed=true"),
		SpireVIP:         envOr("NVKECTL_E2E_SPIRE_SERVER_ADDRESS", substrate.DefaultSpireServerAddress),
		// Matches run.sh: set but empty means the run uses no VIP.
		ControlPlaneVIP: envOrEmpty("NVKECTL_E2E_CONTROL_PLANE_VIP", "172.26.1.1"),
		Substrate:       substrate.DefaultConfig(),
	}
}

// WithScratch returns cfg with the per-run temporary paths added.
func (c Config) WithScratch(files, dirs []string) Config {
	c.ScratchFiles = append(append([]string(nil), c.ScratchFiles...), nonEmpty(files)...)
	c.ScratchDirs = append(append([]string(nil), c.ScratchDirs...), nonEmpty(dirs)...)
	return c
}

func nonEmpty(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// envOrEmpty honours an explicitly empty value, which run.sh uses to mean "no
// VIP" through the ${VAR-default} form rather than ${VAR:-default}.
func envOrEmpty(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return fallback
}
