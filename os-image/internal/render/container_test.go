// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package render_test

import (
	"context"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/containertest"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
	"github.com/dsx-ai-factory/nvke/os-image/internal/render"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

// installSpec depends only on fixture packages, so dpkg never replaces a
// package the base image needs. The kernel and the bootloader are fixtures
// too: the base of the host's architecture depends on them.
const installSpec = `apiVersion: nvke.dev/v1
kind: Release
metadata: {name: nvke-node, series: resolute}
spec:
  architectures: [amd64, arm64]
  inputs:
    ubuntu: {pockets: [release], components: [main]}
  kernel: {amd64: nvke-fixture-kernel, arm64: nvke-fixture-kernel}
  bootloader: {amd64: [nvke-fixture-boot], arm64: [nvke-fixture-boot]}
  packages:
    base: {name: nvke-node-base, depends: [nvke-fixture-a], conflicts: [nvke-fixture-snapd]}
  metapackages: {kata: [nvke-fixture-b]}
  patch: {}
  verify: {foreignPackages: fail}
  layouts:
    - name: lvm
`

// renderAt renders installSpec's base for the host's architecture at version,
// with the lock holding the fixtures at fixtureVersion, and returns the debs.
func renderAt(t *testing.T, nfpm, version, fixtureVersion string) []string {
	t.Helper()
	spec, err := release.Parse([]byte(installSpec))
	require.NoError(t, err)
	digest, err := release.SpecDigest(spec)
	require.NoError(t, err)
	l := &release.Lock{Metadata: release.LockMetadata{Spec: digest}, Packages: map[string][]release.LockedPackage{}}
	for _, arch := range spec.Spec.Architectures {
		l.Packages[arch] = []release.LockedPackage{
			{Name: "nvke-fixture-a", Arch: "all", Version: fixtureVersion, Origin: "ubuntu"},
			{Name: "nvke-fixture-b", Arch: "all", Version: fixtureVersion, Origin: "ubuntu"},
			{Name: "nvke-fixture-boot", Arch: "all", Version: fixtureVersion, Origin: "ubuntu"},
			{Name: "nvke-fixture-kernel", Arch: "all", Version: fixtureVersion, Origin: "ubuntu"},
			{Name: "nvke-node-base", Arch: arch, Origin: "render"},
			{Name: "nvke-node-kata", Arch: "all", Origin: "render"},
		}
	}
	pkgs, err := render.Packages(spec, l, version, runtime.GOARCH)
	require.NoError(t, err)
	debs, err := render.Build(context.Background(), runner.Exec{}, nfpm, filepath.Join(t.TempDir(), "debs"), pkgs)
	require.NoError(t, err)
	return debs
}

// TestContainers installs, upgrades and removes the rendered debs with the
// real apt of every base.
func TestContainers(t *testing.T) {
	rt := containertest.Runtime(t)
	nfpm := nfpmBin(t)
	t.Parallel()
	v1 := renderAt(t, nfpm, "v1.0.0", "1.0")
	v2 := renderAt(t, nfpm, "v1.1.0", "2.0")

	for _, base := range containertest.Bases {
		t.Run(base[strings.LastIndex(base, "/")+1:], func(t *testing.T) {
			t.Parallel()
			c := containertest.Start(t, rt, base)
			copyIn := func(label string, debs []string) []string {
				var out []string
				for _, d := range debs {
					p := path.Join("/tmp/rendered", label, filepath.Base(d))
					c.CopyIn(t, d, p)
					out = append(out, p)
				}
				return out
			}
			fixture := func(name, version string) string {
				return c.BuildDeb(t, containertest.Deb{Package: name, Version: version, Architecture: "all"})
			}
			apt := func(args ...string) containertest.Result {
				return c.Exec(t, append([]string{"env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "-y", "-q"}, args...)...)
			}
			versionOf := func(name string) string {
				r := c.Exec(t, "dpkg-query", "-W", "-f=${Status} ${Version}", name)
				if !strings.HasPrefix(r.Stdout, "install ok installed ") {
					return ""
				}
				return strings.TrimPrefix(r.Stdout, "install ok installed ")
			}
			base1, base2 := copyIn("v1", v1), copyIn("v2", v2)

			// Install: the base takes its pinned dependencies and its group, and
			// removes what it conflicts with.
			c.MustExec(t, "dpkg", "-i", fixture("nvke-fixture-snapd", "1.0"))
			r := apt(append([]string{"install"}, append(base1, fixture("nvke-fixture-a", "1.0"), fixture("nvke-fixture-b", "1.0"),
				fixture("nvke-fixture-kernel", "1.0"), fixture("nvke-fixture-boot", "1.0"))...)...)
			require.Equal(t, 0, r.Code, r.Stderr)
			assert.Equal(t, "1.0.0", versionOf("nvke-node-base"))
			assert.Equal(t, "1.0.0", versionOf("nvke-node-kata"))
			assert.Equal(t, "1.0", versionOf("nvke-fixture-a"))
			assert.Equal(t, "1.0", versionOf("nvke-fixture-kernel"), "the base names its architecture's kernel")
			assert.Equal(t, "1.0", versionOf("nvke-fixture-boot"), "and its bootloader")
			assert.Empty(t, versionOf("nvke-fixture-snapd"), "the base conflicts with it")
			// As the closure step leaves them: only the base is manual.
			c.MustExec(t, "apt-mark", "auto", "nvke-node-kata", "nvke-fixture-a", "nvke-fixture-b", "nvke-fixture-kernel", "nvke-fixture-boot")

			// Upgrade: the group is pinned to the base's version, so the base
			// cannot move without it, and the pinned dependencies move with both.
			r = apt(append([]string{"install", base2[0]}, fixture("nvke-fixture-a", "2.0"))...)
			assert.NotEqual(t, 0, r.Code, "the base upgraded without its group")
			assert.Contains(t, r.Stdout+r.Stderr, "nvke-node-kata (= 1.1.0)")
			r = apt(append([]string{"install"}, append(base2, fixture("nvke-fixture-a", "2.0"), fixture("nvke-fixture-b", "2.0"),
				fixture("nvke-fixture-kernel", "2.0"), fixture("nvke-fixture-boot", "2.0"))...)...)
			require.Equal(t, 0, r.Code, r.Stderr)
			assert.Equal(t, "1.1.0", versionOf("nvke-node-base"))
			assert.Equal(t, "1.1.0", versionOf("nvke-node-kata"))
			assert.Equal(t, "2.0", versionOf("nvke-fixture-a"))
			assert.Equal(t, "2.0", versionOf("nvke-fixture-b"))
			assert.Equal(t, "2.0", versionOf("nvke-fixture-kernel"), "the pinned kernel moves with the base")

			// Remove: purging the base lets autoremove take the closure.
			r = apt("purge", "nvke-node-base")
			require.Equal(t, 0, r.Code, r.Stderr)
			r = apt("--purge", "autoremove")
			require.Equal(t, 0, r.Code, r.Stderr)
			for _, name := range []string{"nvke-node-base", "nvke-node-kata", "nvke-fixture-a", "nvke-fixture-b", "nvke-fixture-kernel", "nvke-fixture-boot"} {
				assert.Empty(t, versionOf(name), "%s is still installed", name)
			}
		})
	}
}
