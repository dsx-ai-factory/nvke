// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package provisiontest_test

import (
	"path"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/containertest"
)

// provisionerFiles are the files the composer takes from os-image/files.
var provisionerFiles = []string{
	"00-dhcp-all.yaml",
	"99-disable-network-config.cfg",
}

// TestComposer runs compose-image-inputs.py once, on the first base, with the
// real nvke-os, reprepro and gpg, and has apt read the repository in its
// output.
func TestComposer(t *testing.T) {
	rt := containertest.Runtime(t)
	t.Parallel()
	bin := containertest.Binary(t, nvkeOSPackage)
	arch := runtime.GOARCH
	l := lockedPackages(t, arch)

	c := containertest.Start(t, rt, containertest.ToolImage(t, rt, containertest.Bases[0]))
	osImage := ctrDir + "/checkout/os-image"
	materials := ctrDir + "/materials"
	output := ctrDir + "/out/image-inputs.tar"
	extracted := ctrDir + "/extracted"
	c.CopyIn(t, bin, ctrNVKEOS)
	c.CopyIn(t, hostComposer, osImage+"/packer/scripts/compose-image-inputs.py")
	copyLocks(t, c, osImage+"/packages")
	c.CopyIn(t, hostFiles, osImage+"/files")

	bindings := map[string][]string{
		"kubeadm-distro": packages(l.streams),
		"ovn":            l.ovn,
		"spire-agent":    {"spire-agent"},
		"doca-ovs":       {"doca-openvswitch-switch"},
		// Each node package has a binding of its own.
		"nvke-node-sysconfig": {"nvke-node-sysconfig"},
		"nvke-node-boot":      {"nvke-node-boot"},
		"nvke-node-identity":  {"nvke-node-identity"},
	}
	debs := buildDebs(t, c, slices.Concat(mainFixtures, []string{"nvke-node-sysconfig", "nvke-node-boot"},
		packages(l.streams), l.ovn)...)
	c.MustExec(t, "mkdir", "-p", materials)
	c.MustExec(t, "cp", debs["nvke-agent"], materials+"/agent")
	for binding, pkgs := range bindings {
		// As the README tells external runners to archive a builder's debs.
		args := []string{"tar", "--format=ustar", "-cf", materials + "/" + binding, "-C", path.Dir(debs["nvke-agent"])}
		for _, pkg := range pkgs {
			args = append(args, path.Base(debs[pkg]))
		}
		c.MustExec(t, args...)
	}

	// Surplus input from an older caller must never be opened, even a FIFO.
	c.MustExec(t, "mkfifo", materials+"/calico")
	r := c.Exec(t, "python3", osImage+"/packer/scripts/compose-image-inputs.py",
		"--materials-dir", materials, "--source-files-dir", osImage+"/files", "--output", output,
		"--source-date-epoch", "315532800", "--architecture", arch, "--version", imageVersion)
	require.Equal(t, 0, r.Code, "compose-image-inputs.py: %s", logs(r))

	c.MustExec(t, "mkdir", "-p", extracted)
	c.MustExec(t, "tar", "-xf", output, "-C", extracted)
	assert.Equal(t, slices.Sorted(slices.Values(append([]string{"debs"}, provisionerFiles...))),
		strings.Fields(c.MustExec(t, "env", "LC_ALL=C", "ls", "-A", extracted)), "the archive's top level")
	for _, name := range provisionerFiles {
		assert.Equal(t, 0, c.Exec(t, "cmp", osImage+"/files/"+name, extracted+"/"+name).Code, "%s holds the source's bytes", name)
	}

	repo := extracted + "/debs"
	assert.NotContains(t, c.MustExec(t, "find", repo, "-type", "f"), "calico")
	c.MustExec(t, "sh", "-c", `rm -rf /etc/apt/sources.list /etc/apt/sources.list.d/* /var/lib/apt/lists/* &&
mkdir -p /etc/apt/sources.list.d && printf '%s\n' "$1" >/etc/apt/sources.list.d/nvke.list`, "sh",
		"deb [signed-by="+repo+"/nvke-archive-keyring.gpg] file:"+repo+" "+suite+" main kubernetes")
	update := c.Exec(t, "apt-get", "update")
	require.Equal(t, 0, update.Code, "apt-get update: %s", logs(update))
	assert.Empty(t, regexp.MustCompile(`(?m)^(W|E|Err):.*$`).FindAllString(update.Stdout+update.Stderr, -1),
		"apt-get update: %s", logs(update))
	for _, pkg := range []string{"nvke-agent", l.streams[0].pkg} {
		r := c.Exec(t, "apt-get", "install", "--simulate", pkg)
		assert.Equal(t, 0, r.Code, "apt-get install --simulate %s: %s", pkg, logs(r))
	}
	// A valid deb hidden under an innocent transport filename in a consumed
	// binding must reach the real publisher's control-field rejection.
	for _, pkg := range []string{
		"nvke-cni-calico-images-3.30.1", "nvke-cni-calico-manifests-3.30.1",
		"nke-cni-calico-images-3.30.1", "nke-cni-calico-manifests-3.30.1",
	} {
		deb := buildDebs(t, c, pkg)[pkg]
		c.MustExec(t, "cp", deb, path.Dir(deb)+"/innocent.deb")
		args := []string{"tar", "--format=ustar", "-cf", materials + "/ovn", "-C", path.Dir(deb), "innocent.deb"}
		for _, ovn := range l.ovn {
			args = append(args, path.Base(debs[ovn]))
		}
		c.MustExec(t, args...)
		rejectedOutput := output + ".rejected-" + pkg
		rejected := c.Exec(t, "python3", osImage+"/packer/scripts/compose-image-inputs.py",
			"--materials-dir", materials, "--source-files-dir", osImage+"/files", "--output", rejectedOutput,
			"--source-date-epoch", "315532800", "--architecture", arch, "--version", imageVersion)
		assert.NotEqual(t, 0, rejected.Code, logs(rejected))
		assert.Contains(t, rejected.Stderr, "Calico excluded: "+pkg)
		assert.NotEqual(t, 0, c.Exec(t, "test", "-e", rejectedOutput).Code)
	}
}
