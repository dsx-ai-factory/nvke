// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package teardown

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"github.com/dsx-ai-factory/nvke/cli/e2e/bootstrap/substrate"
)

// kindProvider makes kind use nerdctl. Bare, kind asks Docker, sees none of
// nerdctl's clusters and answers "no cluster" without checking.
const kindProvider = "KIND_EXPERIMENTAL_PROVIDER=nerdctl"

// bridgeFor returns the host bridge of a nerdctl network, which nerdctl names
// br-<first 12 of the network ID>. A network that does not exist yields an
// empty name and no error: there is then no bridge to clean up.
func bridgeFor(ctx context.Context, network string) (string, error) {
	out, err := exec.CommandContext(ctx, substrate.ContainerCLI,
		"network", "inspect", "--format", "{{.Id}}", network).Output()
	if err != nil {
		return "", nil
	}
	id := strings.TrimSpace(string(out))
	if len(id) < 12 {
		return "", fmt.Errorf("network %q reported an unusable id %q", network, id)
	}
	return "br-" + id[:12], nil
}

// stopSimProcess stops nico-sim through the PID file it wrote. A stale file
// whose process is gone, or whose PID now belongs to something else, is left
// alone: the run records the PID it started, so a mismatch means ours exited.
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
				"ps", "-aq", "--filter", "label="+label).Output()
			if err != nil {
				return nil // no container runtime, or nothing matched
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
// The rules are found by the node bridge alone rather than by both ends. A rule
// names the bridge it was created against, and nerdctl gives a recreated
// network a new bridge, so the other end of a rule left by an earlier run may
// name a bridge that no longer exists. Deleting by the pair, as the shell did,
// cannot match those and they accumulate: this is how two rules naming a dead
// kind bridge survived every run that had already "removed" them.
func removeForwardRules(nodeNetwork string) Step {
	return Step{
		Name: "forward rules",
		Run: func(ctx context.Context, log Logf) error {
			bridge, err := bridgeFor(ctx, nodeNetwork)
			if err != nil || bridge == "" {
				return err
			}
			out, err := exec.CommandContext(ctx, "iptables", "-S", "FORWARD").Output()
			if err != nil {
				return nil // no iptables, or no permission to read it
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
func deleteKindCluster(name string) Step {
	return Step{
		Name: "bootstrap kind cluster",
		Run: func(ctx context.Context, log Logf) error {
			cmd := exec.CommandContext(ctx, "kind", "get", "clusters")
			cmd.Env = append(os.Environ(), kindProvider)
			out, err := cmd.Output()
			if err != nil || !slicesContainsLine(string(out), name) {
				return nil
			}
			log("teardown: deleting the kept bootstrap kind cluster %s", name)
			del := exec.CommandContext(ctx, "kind", "delete", "cluster", "--name", name)
			del.Env = append(os.Environ(), kindProvider)
			if out, err := del.CombinedOutput(); err != nil {
				return fmt.Errorf("deleting kind cluster %s: %w: %s", name, err, strings.TrimSpace(string(out)))
			}
			return nil
		},
	}
}

func slicesContainsLine(out, want string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == want {
			return true
		}
	}
	return false
}

// removeContainer stops and removes one container by name, and drops the host
// route its BGP session installed. Stopping it first lets FRR withdraw the
// route; the explicit delete covers a speaker that could not.
func removeContainer(name, vip string) Step {
	return Step{
		Name: "BGP speaker " + name,
		Run: func(ctx context.Context, log Logf) error {
			if exec.CommandContext(ctx, substrate.ContainerCLI, "inspect", name).Run() != nil {
				return nil
			}
			log("teardown: stopping the FRR BGP speaker %s", name)
			_ = exec.CommandContext(ctx, substrate.ContainerCLI, "stop", "--time", "10", name).Run()
			_ = exec.CommandContext(ctx, substrate.ContainerCLI, "rm", "-f", name).Run()
			if vip != "" {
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
