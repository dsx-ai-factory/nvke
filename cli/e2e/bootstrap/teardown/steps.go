// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package teardown

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/dsx-ai-factory/nvke/cli/e2e/bootstrap/substrate"
	"github.com/dsx-ai-factory/nvke/cli/internal/extcmd"
)

// kindProvider makes kind use nerdctl. Bare, kind asks Docker, sees none of
// nerdctl's clusters and answers "no cluster" without checking.
const kindProvider = "KIND_EXPERIMENTAL_PROVIDER=nerdctl"

// bridgeFor returns the host bridge of a nerdctl network, which nerdctl names
// br-<first 12 of the network ID>. A network that does not exist yields an
// empty name and no error: there is then no bridge to clean up.
//
// Any other failure is returned. "Could not ask" is not "nothing to remove":
// reporting it as absent leaves the bridge's addresses and rules in place and
// says the teardown succeeded.
func bridgeFor(ctx context.Context, network string) (string, error) {
	out, err := exec.CommandContext(ctx, substrate.ContainerCLI,
		"network", "inspect", "--format", "{{.Id}}", network).CombinedOutput()
	if err != nil {
		if isAbsent(string(out)) {
			return "", nil
		}
		return "", fmt.Errorf("inspecting network %q: %w: %s", network, err, strings.TrimSpace(string(out)))
	}
	id := strings.TrimSpace(string(out))
	if len(id) < 12 {
		return "", fmt.Errorf("network %q reported an unusable id %q", network, id)
	}
	return "br-" + id[:12], nil
}

// isAbsent reports whether a container CLI failure means the thing asked about
// does not exist, as opposed to the CLI being unreachable or refusing.
func isAbsent(output string) bool {
	out := strings.ToLower(output)
	return strings.Contains(out, "not found") || strings.Contains(out, "no such")
}

// stopSimProcess stops nico-sim through the PID file it wrote. A stale file
// whose process is gone is left alone.
//
// A PID the system has since reused is not told apart: signal 0 succeeds for
// any live process, and this signals it. The file is written per run and read
// on that run's way out, so the window is small.
func stopSimProcess(pidFile string) Step {
	return Step{
		Name: "nico-sim process",
		Run: func(_ context.Context, log Logf) error {
			raw, err := os.ReadFile(pidFile)
			if err != nil {
				return nil // never started, or already cleaned up
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err != nil || pid <= 0 {
				return nil
			}
			proc, err := os.FindProcess(pid)
			if err != nil {
				return nil
			}
			if err := proc.Signal(syscall.Signal(0)); err != nil {
				return nil // not running
			}
			log("teardown: stopping nico-sim (pid %d)", pid)
			if err := proc.Signal(syscall.SIGTERM); err != nil {
				return fmt.Errorf("signalling nico-sim pid %d: %w", pid, err)
			}
			return nil
		},
	}
}

// removeLabelledContainers removes every container carrying label, which is how
// the workers nico-sim created are found.
func removeLabelledContainers(label string) Step {
	return Step{
		Name: "nico-sim worker containers",
		Run: func(ctx context.Context, log Logf) error {
			out, err := exec.CommandContext(ctx, substrate.ContainerCLI,
				"ps", "-aq", "--filter", "label="+label).CombinedOutput()
			if err != nil {
				return fmt.Errorf("listing containers labelled %s: %w: %s", label, err, strings.TrimSpace(string(out)))
			}
			ids := strings.Fields(string(out))
			if len(ids) == 0 {
				return nil
			}
			log("teardown: removing %d worker container(s) nico-sim created", len(ids))
			args := append([]string{"rm", "-f"}, ids...)
			if out, err := exec.CommandContext(ctx, substrate.ContainerCLI, args...).CombinedOutput(); err != nil {
				return fmt.Errorf("removing worker containers: %w: %s", err, strings.TrimSpace(string(out)))
			}
			return nil
		},
	}
}

// removeSpireVIP removes the SPIRE VIP from the node network's bridge.
func removeSpireVIP(network, vip string) Step {
	return Step{
		Name: "SPIRE VIP address",
		Run: func(ctx context.Context, log Logf) error {
			bridge, err := bridgeFor(ctx, network)
			if err != nil || bridge == "" {
				return err
			}
			log("teardown: removing %s from %s", vip, bridge)
			// Absent address: `ip` exits non-zero, which is not a failure here.
			_ = exec.CommandContext(ctx, "ip", "address", "del", vip+"/32", "dev", bridge).Run()
			return nil
		},
	}
}

// removeForwardRules removes every FORWARD rule that names the node bridge:
// the cross-bridge pair the bootstrap cluster and the fake nodes reach each
// other through, and the same-bridge rule the control-plane VIP needs.
//
// A rule matches on the node bridge at either end, not on both ends together,
// because the other end may name a bridge a recreated network has replaced.
func removeForwardRules(nodeNetwork string) Step {
	return Step{
		Name: "forward rules",
		Run: func(ctx context.Context, log Logf) error {
			bridge, err := bridgeFor(ctx, nodeNetwork)
			if err != nil || bridge == "" {
				return err
			}
			out, err := exec.CommandContext(ctx, "iptables", "-S", "FORWARD").CombinedOutput()
			if err != nil {
				return fmt.Errorf("reading the FORWARD chain: %w: %s", err, strings.TrimSpace(string(out)))
			}
			specs := forwardAcceptRules(string(out), bridge)
			if len(specs) == 0 {
				return nil
			}
			log("teardown: removing %d FORWARD rule(s) naming %s", len(specs), bridge)
			for _, spec := range specs {
				args := append([]string{"-D", "FORWARD"}, spec...)
				_ = exec.CommandContext(ctx, "iptables", args...).Run()
			}
			return nil
		},
	}
}

// forwardAcceptRules returns the argument list of every `-A FORWARD -i X -o Y
// -j ACCEPT` rule in out where X or Y is bridge.
//
// The shape is matched exactly, so only rules of the form this suite inserts
// are returned. A CNI or firewall rule that mentions the same bridge carries a
// match or jumps to a chain, which gives it a different shape and leaves it
// alone.
func forwardAcceptRules(out, bridge string) [][]string {
	var rules [][]string
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) != 8 {
			continue
		}
		if f[0] != "-A" || f[1] != "FORWARD" || f[2] != "-i" || f[4] != "-o" || f[6] != "-j" || f[7] != "ACCEPT" {
			continue
		}
		if f[3] != bridge && f[5] != bridge {
			continue
		}
		rules = append(rules, f[2:])
	}
	return rules
}

// deleteKindCluster removes the bootstrap cluster `bootstrap site` was told to
// keep. The happy path deletes it earlier, where the suite can assert on it;
// this is the failure-path net.
//
// A kind that cannot be asked is reported rather than read as "no cluster":
// the cluster would stay, and the next run's stage 2 trips over it.
func deleteKindCluster(name string) Step {
	return Step{
		Name: "bootstrap kind cluster",
		Run: func(ctx context.Context, log Logf) error {
			kind := extcmd.Kind{Run: kindWithNerdctl}
			clusters, err := kind.Clusters(ctx)
			if err != nil {
				return fmt.Errorf("listing kind clusters: %w", err)
			}
			if !slices.Contains(clusters, name) {
				return nil
			}
			log("teardown: deleting the kept bootstrap kind cluster %s", name)
			if err := kind.DeleteCluster(ctx, name); err != nil {
				return fmt.Errorf("deleting kind cluster %s: %w", name, err)
			}
			return nil
		},
	}
}

// kindWithNerdctl is the extcmd.RunFunc kind is driven through. extcmd.RunOnHost
// does not set an environment, and bare kind asks Docker, sees none of
// nerdctl's clusters and answers "no cluster" without checking.
func kindWithNerdctl(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), kindProvider)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// removeContainer stops and removes one container by name, and drops the host
// route its BGP session installed. Stopping it first lets FRR withdraw the
// route; the explicit delete covers a speaker that could not.
//
// Only the container half is conditional. A route outlives the speaker that
// installed it -- a container removed by hand, or a previous teardown that got
// that far and no further -- and gating the delete on the container being
// there would leave such a route with nothing able to remove it.
func removeContainer(name, vip string) Step {
	return Step{
		Name: "BGP speaker " + name,
		Run: func(ctx context.Context, log Logf) error {
			if exec.CommandContext(ctx, substrate.ContainerCLI, "inspect", name).Run() == nil {
				log("teardown: stopping the FRR BGP speaker %s", name)
				_ = exec.CommandContext(ctx, substrate.ContainerCLI, "stop", "--time", "10", name).Run()
				_ = exec.CommandContext(ctx, substrate.ContainerCLI, "rm", "-f", name).Run()
			}
			if vip != "" {
				// Absent route: `ip` exits non-zero, which is not a failure here.
				_ = exec.CommandContext(ctx, "ip", "route", "del", vip+"/32").Run()
			}
			return nil
		},
	}
}

// stopSubstrate removes the fake node containers. Keep is forced off: the plan
// already decided, and leaving it set here would make one switch disagree with
// another.
func stopSubstrate(cfg substrate.Config) Step {
	return Step{
		Name: "fake node containers",
		Run: func(ctx context.Context, log Logf) error {
			cfg.Keep = false
			s, err := substrate.Attach(cfg, log)
			if err != nil {
				return nil // nothing was started
			}
			s.Stop(ctx)
			return nil
		},
	}
}

// removeScratch removes the run's temporary files and directories, last, so a
// step that needed one still had it.
func removeScratch(files, dirs []string) Step {
	return Step{
		Name: "scratch files",
		Run: func(_ context.Context, log Logf) error {
			log("teardown: removing %d scratch file(s) and %d director(ies)", len(files), len(dirs))
			for _, f := range files {
				_ = os.Remove(f)
			}
			for _, d := range dirs {
				_ = os.RemoveAll(d)
			}
			return nil
		},
	}
}

// removeSecrets removes credential material. It runs whether or not the plan
// tears down: a kept run leaves a cluster to inspect, not an etcd encryption
// key, the values the secret scan was given, or the raw ciphertext a stage
// wrote beside them.
func removeSecrets(files, dirs []string) Step {
	return Step{
		Name: "credential material",
		Run: func(_ context.Context, log Logf) error {
			log("teardown: removing %d secret file(s) and %d director(ies)", len(files), len(dirs))
			var errs []error
			for _, f := range files {
				if err := os.Remove(f); err != nil && !os.IsNotExist(err) {
					errs = append(errs, err)
				}
			}
			for _, d := range dirs {
				if err := os.RemoveAll(d); err != nil {
					errs = append(errs, err)
				}
			}
			return errors.Join(errs...)
		},
	}
}
