// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package provisiontest_test

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/containertest"
)

const (
	nvkeOSPackage = "github.com/dsx-ai-factory/nvke/os-image/cmd/nvke-os"
	// The host paths are relative to this package.
	hostPackages     = "../../packages"
	hostFiles        = "../../files"
	hostProvision    = "../../packer/scripts/provision.sh"
	hostBootSmoke    = "../../packer/scripts/boot-smoke.sh"
	hostComposer     = "../../packer/scripts/compose-image-inputs.py"
	hostSnapshotTest = "../../packer/image-tests/test_ubuntu_snapshot.py"

	// ctrNVKEOS is the nvke-os binary in a container, on PATH.
	ctrNVKEOS = "/usr/local/bin/nvke-os"
	// ctrDir holds what a test writes in a container, the fixture debs and
	// provision.sh's SRC aside.
	ctrDir = "/srv/nvke-provisiontest"
	// ctrPackages is the --packages-dir publish is given.
	ctrPackages = ctrDir + "/packages"
	// src is provision.sh's SRC, where Packer uploads the image inputs.
	src = "/var/tmp/nke-image"
	// imageVersion is the --version of every publish, as git describe
	// prints it, and suite the suite publish names after it.
	imageVersion = "v1.2.3-4-gabcdef0"
	suite        = "nvke-" + imageVersion
	// fixtureVersion is the Version of every fixture deb.
	fixtureVersion = "1.0"
	// snapshot is the Ubuntu snapshot URI test_provision.py's fixtures use.
	snapshot = "https://snapshot.ubuntu.com/ubuntu/20261119T000000Z"
	// postinstRecord is where nvke-agent's postinst writes the
	// NKE_AGENT_SKIP_START it saw, or "unset".
	postinstRecord = "/var/tmp/nvke-provisiontest-agent-postinst"
)

// catalogUpdate is provision.sh's last apt-get update, of nke-local.list alone.
var catalogUpdate = []string{
	"apt-get", "update",
	"-o", "Dir::Etc::sourcelist=/etc/apt/sources.list.d/nke-local.list",
	"-o", "Dir::Etc::sourceparts=-",
	"-o", "APT::Get::List-Cleanup=0",
}

// signatureFailures are the phrases, one of which apt prints when it refuses a
// suite's signature (see the publish package's container test).
var signatureFailures = []string{"is not signed", "BADSIG", "NO_PUBKEY", "OpenPGP signature verification failed"}

// lockKinds are the package directories whose locks select the catalog.
var lockKinds = []string{"kubeadm-distro", "cni-calico", "cni-ovn"}

// mainFixtures are the packages, outside the catalog, that provision.sh
// installs from main by name.
var mainFixtures = []string{"nvke-agent", "nvke-node-identity", "spire-agent", "doca-openvswitch-switch"}

// stream is a kubeadm-distro lock and the package it stands for.
type stream struct{ lock, pkg string }

// locked holds the catalog packages that the locks for one architecture stand
// for, by catalog's mapping, each list sorted.
type locked struct {
	streams []stream
	// calico and ovn are the CNI packages, and manifests the Calico manifests
	// packages among calico.
	calico, ovn, manifests []string
}

// lockedPackages reads the lock names for arch under hostPackages.
func lockedPackages(t *testing.T, arch string) locked {
	t.Helper()
	locks := func(kind string) []string {
		entries, err := os.ReadDir(filepath.Join(hostPackages, kind, "lock", arch))
		require.NoError(t, err)
		var names []string
		for _, e := range entries {
			if name, ok := strings.CutSuffix(e.Name(), ".lock"); ok && !e.IsDir() {
				names = append(names, name)
			}
		}
		require.NotEmpty(t, names, "%s locks for %s", kind, arch)
		slices.Sort(names)
		return names
	}
	var l locked
	for _, lock := range locks("kubeadm-distro") {
		l.streams = append(l.streams, stream{lock: lock, pkg: "nvke-kubeadm-distro-" + strings.TrimPrefix(lock, "v")})
	}
	for _, lock := range locks("cni-calico") {
		x := strings.TrimPrefix(lock, "v")
		l.manifests = append(l.manifests, "nvke-cni-calico-manifests-"+x)
		l.calico = append(l.calico, "nvke-cni-calico-manifests-"+x, "nvke-cni-calico-images-"+x)
	}
	for _, lock := range locks("cni-ovn") {
		s := strings.TrimPrefix(lock, "v")
		l.ovn = append(l.ovn, "nvke-cni-ovn-charts-"+s, "nvke-cni-ovn-images-"+s)
	}
	slices.Sort(l.calico)
	slices.Sort(l.ovn)
	return l
}

// packages returns the package of each stream.
func packages(streams []stream) []string {
	var pkgs []string
	for _, s := range streams {
		pkgs = append(pkgs, s.pkg)
	}
	return pkgs
}

// fixtureFile is the one file the fixture deb of pkg ships, and fixtureContent
// what it holds.
func fixtureFile(pkg string) string    { return "/usr/share/nvke-provisiontest/" + pkg }
func fixtureContent(pkg string) string { return "nvke provisiontest fixture " + pkg + "\n" }

// fixture is the fixture deb of pkg. nvke-agent's postinst records
// NKE_AGENT_SKIP_START, doca-openvswitch-switch Provides openvswitch-switch as
// the real one does, and every stream Provides nvke-kubeadm-distro.
func fixture(pkg string) containertest.Deb {
	d := containertest.Deb{
		Package: pkg, Version: fixtureVersion, Architecture: runtime.GOARCH,
		Files: map[string]string{fixtureFile(pkg): fixtureContent(pkg)},
	}
	switch {
	case pkg == "nvke-agent":
		// = rather than -, which name-check would read as part of the
		// variable's name. Either expands to unset only when it is unset.
		d.Postinst = "#!/bin/sh\nset -e\nprintf '%s\\n' \"${NKE_AGENT_SKIP_START=unset}\" >" + postinstRecord + "\n"
	case pkg == "doca-openvswitch-switch":
		d.Provides = []string{"openvswitch-switch"}
	case strings.HasPrefix(pkg, "nvke-kubeadm-distro-"):
		d.Provides = []string{"nvke-kubeadm-distro"}
	}
	return d
}

// buildDebs builds the fixture deb of each of pkgs in c and returns their
// paths there, by package.
func buildDebs(t *testing.T, c *containertest.Container, pkgs ...string) map[string]string {
	t.Helper()
	debs := map[string]string{}
	for _, pkg := range pkgs {
		debs[pkg] = c.BuildDeb(t, fixture(pkg))
	}
	return debs
}

// copyLocks copies the package locks into dir in c, one directory per kind.
func copyLocks(t *testing.T, c *containertest.Container, dir string) {
	t.Helper()
	for _, kind := range lockKinds {
		c.CopyIn(t, filepath.Join(hostPackages, kind, "lock"), path.Join(dir, kind, "lock"))
	}
}

// start starts a container of base's tool image with nvke-os on PATH and the
// package locks in ctrPackages.
func start(t *testing.T, rt, base, nvkeOS string) *containertest.Container {
	t.Helper()
	c := containertest.Start(t, rt, containertest.ToolImage(t, rt, base))
	c.CopyIn(t, nvkeOS, ctrNVKEOS)
	copyLocks(t, c, ctrPackages)
	return c
}

// publish runs nvke-os publish of the debs in debs to ${SRC}/debs, with
// --k8s-versions naming the locks of streams.
func publish(t *testing.T, c *containertest.Container, debs string, streams []stream) {
	t.Helper()
	var locks []string
	for _, s := range streams {
		locks = append(locks, s.lock)
	}
	c.MustExec(t, "mkdir", "-p", src)
	c.MustExec(t, ctrNVKEOS, "publish", "--debs", debs, "--out", src+"/debs", "--version", imageVersion,
		"--arch", runtime.GOARCH, "--packages-dir", ctrPackages, "--k8s-versions", strings.Join(locks, ","))
}

// block returns the lines strictly between the `# BEGIN <name>` and
// `# END <name>` lines of the script at hostPath, each of which must occur
// once. The rest of a BEGIN line is prose.
func block(t *testing.T, hostPath, name string) string {
	t.Helper()
	text, err := os.ReadFile(hostPath)
	require.NoError(t, err)
	lines := strings.SplitAfter(string(text), "\n")
	var begin, end []int
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\n")
		if line == "# BEGIN "+name || strings.HasPrefix(line, "# BEGIN "+name+" ") {
			begin = append(begin, i)
		}
		if line == "# END "+name {
			end = append(end, i)
		}
	}
	require.Len(t, begin, 1, "%s: the BEGIN %s lines", hostPath, name)
	require.Len(t, end, 1, "%s: the END %s lines", hostPath, name)
	require.Less(t, begin[0], end[0], "%s: BEGIN %s comes before its END", hostPath, name)
	return strings.Join(lines[begin[0]+1:end[0]], "")
}

// inScriptOrder returns the steps in the order their BEGIN lines appear in
// hostPath. A step is a block's name and the shell to run for it: the block
// itself, or a stand-in for it. Moving a block in the script moves its step
// here too, so the run's outcome shows a step the script runs too late.
func inScriptOrder(t *testing.T, hostPath string, steps map[string]string) []string {
	t.Helper()
	text, err := os.ReadFile(hostPath)
	require.NoError(t, err)
	lines := strings.Split(string(text), "\n")
	names := make([]string, 0, len(steps))
	at := make(map[string]int, len(steps))
	for name := range steps {
		for i, line := range lines {
			if line == "# BEGIN "+name || strings.HasPrefix(line, "# BEGIN "+name+" ") {
				require.NotContains(t, at, name, "%s: more than one BEGIN %s line", hostPath, name)
				at[name] = i
			}
		}
		require.Contains(t, at, name, "%s: the BEGIN %s line", hostPath, name)
		names = append(names, name)
	}
	slices.SortFunc(names, func(a, b string) int { return at[a] - at[b] })
	ordered := make([]string, 0, len(names))
	for _, name := range names {
		ordered = append(ordered, steps[name])
	}
	return ordered
}

// script copies parts, each ending in a newline, into c as one script and
// returns its path there.
func script(t *testing.T, c *containertest.Container, name string, parts ...string) string {
	t.Helper()
	host := filepath.Join(t.TempDir(), name)
	writeFile(t, host, strings.Join(parts, ""))
	ctr := path.Join(ctrDir, "scripts", name)
	c.CopyIn(t, host, ctr)
	return ctr
}

// writeFile writes content to the host file p, creating its parent.
func writeFile(t *testing.T, p, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
}

// provisionPrelude is the shell provision.sh's blocks run in: provision.sh's
// own options and SRC, and a sudo that runs its arguments, since the tool
// images have no sudo and the tests run as root. provision.sh defaults
// INSTALL_FROM_SUITE on at its top, which the blocks do not include, so the
// prelude names the value: most tests exercise the per-package path, which
// stays until NVKR's switch-over (#2677). A test of the switch-on path assigns
// INSTALL_FROM_SUITE=1 after the prelude.
const provisionPrelude = `set -euo pipefail
SRC=` + src + `
INSTALL_FROM_SUITE=0
sudo() { "$@"; }
`

// logs formats a result for a failure message.
func logs(r containertest.Result) string {
	return fmt.Sprintf("exit %d\nstdout:\n%s\nstderr:\n%s", r.Code, r.Stdout, r.Stderr)
}

// sourcesMatching returns the apt source files, the main list and the parts,
// that hold a match for the case-insensitive extended regular expression re.
func sourcesMatching(t *testing.T, c *containertest.Container, re string) string {
	t.Helper()
	return c.MustExec(t, "sh", "-c", `for f in /etc/apt/sources.list /etc/apt/sources.list.d/*; do
  if [ -f "$f" ] && grep -Eiq -e "$1" "$f"; then echo "$f"; fi
done`, "sh", re)
}

// assertNoHTTPServer asserts that no process in c runs http.server, waiting a
// few seconds for one that was just sent SIGTERM. It reads /proc, because the
// bases have no ps; a zombie's command line is empty.
func assertNoHTTPServer(t *testing.T, c *containertest.Container) {
	t.Helper()
	// The bracket keeps the pattern from matching the shell and grep that
	// carry it.
	list := func() string {
		return c.MustExec(t, "sh", "-c", `for f in /proc/[0-9]*/cmdline; do
  tr '\0' ' ' <"$f" 2>/dev/null | grep -e 'http[.]server' || true
done`)
	}
	servers := list()
	for deadline := time.Now().Add(5 * time.Second); servers != "" && time.Now().Before(deadline); servers = list() {
		time.Sleep(200 * time.Millisecond)
	}
	assert.Empty(t, servers, "processes running http.server")
}
