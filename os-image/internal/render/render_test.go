// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package render_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
	"github.com/dsx-ai-factory/nvke/os-image/internal/render"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

var update = flag.Bool("update", false, "rewrite the golden control files")

// EnvNFPM names the nfpm binary the Build tests run; `make test` sets it.
const EnvNFPM = "NFPM_BIN"

const version = "v1.2.3-4-gabcdef0"

const specYAML = `apiVersion: nvke.dev/v1
kind: Release
metadata: {name: nvke-node, series: resolute}
spec:
  architectures: [amd64, arm64]
  inputs:
    ubuntu: {pockets: [release, updates], components: [main]}
    local: [{name: nvke, path: out/debs}]
  kernel: {amd64: linux-nvidia, arm64: linux-nvidia-64k}
  bootloader: {amd64: [grub-efi-amd64-signed], arm64: [grub-efi-arm64-signed]}
  packages:
    base:
      name: nvke-node-base
      depends: [ubuntu-minimal, nvke-agent, mawk, "libfoo (>= 1)"]
      conflicts: [snapd, unattended-upgrades]
  metapackages: {kata: ["erofs-utils (>= 1.8.2)"], tools: [lvm2]}
  patch: {}
  verify: {foreignPackages: fail}
  layouts:
    - name: lvm
`

// fixture is specYAML and a lock resolved from it. libfoo differs by
// architecture, which each architecture's base pins for itself.
func fixture(t *testing.T) (*release.Release, *release.Lock) {
	t.Helper()
	spec, err := release.Parse([]byte(specYAML))
	require.NoError(t, err)
	digest, err := release.SpecDigest(spec)
	require.NoError(t, err)
	l := &release.Lock{Metadata: release.LockMetadata{Spec: digest}, Packages: map[string][]release.LockedPackage{}}
	for _, arch := range spec.Spec.Architectures {
		foo := map[string]string{"amd64": "1.0-1", "arm64": "1.1-1"}[arch]
		kernel := map[string]string{"amd64": "linux-nvidia", "arm64": "linux-nvidia-64k"}[arch]
		grub := map[string]string{"amd64": "grub-efi-amd64-signed", "arm64": "grub-efi-arm64-signed"}[arch]
		l.Packages[arch] = []release.LockedPackage{
			{Name: "erofs-utils", Arch: arch, Version: "1.9.1-1", Origin: "ubuntu"},
			{Name: grub, Arch: arch, Version: "2.14-1", Origin: "ubuntu"},
			{Name: kernel, Arch: arch, Version: "7.0.0.1010." + arch, Origin: "ubuntu"},
			{Name: "libfoo", Arch: arch, Version: foo, Origin: "ubuntu"},
			{Name: "lvm2", Arch: arch, Version: "2.03.31-2ubuntu3", Origin: "ubuntu"},
			{Name: "mawk", Arch: arch, Version: "1.3.4.20250131-1", Origin: "ubuntu"},
			{Name: "nvke-agent", Arch: arch, Origin: "local/nvke"},
			{Name: "nvke-kubeadm-distro-1.37.4", Arch: arch, Version: "2", Origin: "lock/kubeadm-distro", Component: "kubernetes", Stream: "kubernetes/1.37.4"},
			{Name: "nvke-node-base", Arch: arch, Origin: "render"},
			{Name: "nvke-node-kata", Arch: "all", Origin: "render"},
			{Name: "nvke-node-tools", Arch: "all", Origin: "render"},
			{Name: "ubuntu-minimal", Arch: arch, Version: "1.570.4", Origin: "ubuntu"},
		}
	}
	return spec, l
}

func TestPackages(t *testing.T) {
	spec, l := fixture(t)
	pkgs, err := render.Packages(spec, l, version, "amd64")
	require.NoError(t, err)
	require.Len(t, pkgs, 3)

	base, kata, tools := pkgs[0], pkgs[1], pkgs[2]
	assert.Equal(t, "nvke-node-base", base.Name)
	assert.Equal(t, "1.2.3-4-gabcdef0", base.Version)
	assert.Equal(t, "amd64", base.Arch)
	assert.Equal(t, "all", kata.Arch)
	assert.Equal(t, "metapackages", base.Section)
	assert.Equal(t, []string{
		"ubuntu-minimal (= 1.570.4)",
		"nvke-agent", // built per commit: named only
		"mawk (= 1.3.4.20250131-1)",
		"libfoo (= 1.0-1)", // this architecture's own version, though arm64 differs
		"linux-nvidia (= 7.0.0.1010.amd64)",
		"grub-efi-amd64-signed (= 2.14-1)",
		"nvke-node-kata (= 1.2.3-4-gabcdef0)",
		"nvke-node-tools (= 1.2.3-4-gabcdef0)",
	}, base.Depends)
	assert.Equal(t, []string{"snapd", "unattended-upgrades"}, base.Conflicts)

	assert.Equal(t, "nvke-node-kata", kata.Name)
	assert.Equal(t, "admin", kata.Section)
	assert.Equal(t, []string{"erofs-utils (= 1.9.1-1)"}, kata.Depends)
	assert.Empty(t, kata.Conflicts)
	assert.Equal(t, []string{"lvm2 (= 2.03.31-2ubuntu3)"}, tools.Depends)
}

// TestPackagesPinsACatalogDependency pins a lock/* dependency that carries a
// component, as any other locked one.
func TestPackagesPinsACatalogDependency(t *testing.T) {
	_, l := fixture(t)
	spec, err := release.Parse([]byte(strings.Replace(specYAML, "mawk,", "mawk, nvke-kubeadm-distro-1.37.4,", 1)))
	require.NoError(t, err)
	l.Metadata.Spec, err = release.SpecDigest(spec)
	require.NoError(t, err)
	pkgs, err := render.Packages(spec, l, version, "amd64")
	require.NoError(t, err)
	assert.Contains(t, pkgs[0].Depends, "nvke-kubeadm-distro-1.37.4 (= 2)")
}

// TestPackagesFromASealedLock keeps a local deb a bare name though the sealed
// lock records its version.
func TestPackagesFromASealedLock(t *testing.T) {
	spec, l := fixture(t)
	for arch := range l.Packages {
		for i := range l.Packages[arch] {
			if p := &l.Packages[arch][i]; p.Version == "" {
				p.Version = "1.2.3-4-gabcdef0"
			}
		}
	}
	pkgs, err := render.Packages(spec, l, version, "amd64")
	require.NoError(t, err)
	assert.Contains(t, pkgs[0].Depends, "nvke-agent")
	assert.Contains(t, pkgs[0].Depends, "nvke-node-kata (= 1.2.3-4-gabcdef0)")
}

// TestPackagesMixedOrigins keeps a name bare in the base of the architecture
// that takes it from a local deb, whose version a pin could not meet, and pins
// it in the base of the other.
func TestPackagesMixedOrigins(t *testing.T) {
	spec, l := fixture(t)
	for i, p := range l.Packages["arm64"] {
		if p.Name == "mawk" {
			l.Packages["arm64"][i] = release.LockedPackage{Name: "mawk", Arch: "arm64", Origin: "local/nvke"}
		}
	}
	arm, err := render.Packages(spec, l, version, "arm64")
	require.NoError(t, err)
	assert.Contains(t, arm[0].Depends, "mawk")
	amd, err := render.Packages(spec, l, version, "amd64")
	require.NoError(t, err)
	assert.Contains(t, amd[0].Depends, "mawk (= 1.3.4.20250131-1)")
}

// TestPackagesNameMissingOnOneArch keeps a name bare where the architecture
// locks no package of that name, as when another provides it, and pins it on
// the other. A group, one deb for both, pins only what both hold.
func TestPackagesNameMissingOnOneArch(t *testing.T) {
	spec, l := fixture(t)
	l.Packages["arm64"] = slices.DeleteFunc(l.Packages["arm64"], func(p release.LockedPackage) bool { return p.Name == "mawk" || p.Name == "lvm2" })
	arm, err := render.Packages(spec, l, version, "arm64")
	require.NoError(t, err)
	assert.Contains(t, arm[0].Depends, "mawk")
	amd, err := render.Packages(spec, l, version, "amd64")
	require.NoError(t, err)
	assert.Contains(t, amd[0].Depends, "mawk (= 1.3.4.20250131-1)")
	assert.Equal(t, []string{"lvm2"}, amd[2].Depends, "a group is shared, so lvm2 stays bare when arm64 lacks it")
}

// TestPackagesPerArchitecture gives each architecture its own base: its own
// kernel and bootloader, pinned to its own versions, built for it.
func TestPackagesPerArchitecture(t *testing.T) {
	spec, l := fixture(t)
	arm, err := render.Packages(spec, l, version, "arm64")
	require.NoError(t, err)
	assert.Equal(t, "arm64", arm[0].Arch)
	assert.Equal(t, "nvke-node-base_1.2.3-4-gabcdef0_arm64.deb", arm[0].Filename())
	assert.Contains(t, arm[0].Depends, "linux-nvidia-64k (= 7.0.0.1010.arm64)")
	assert.Contains(t, arm[0].Depends, "grub-efi-arm64-signed (= 2.14-1)")
	assert.Contains(t, arm[0].Depends, "libfoo (= 1.1-1)")
	assert.NotContains(t, arm[0].Depends, "linux-nvidia (= 7.0.0.1010.amd64)")
	assert.Equal(t, "nvke-node-kata_1.2.3-4-gabcdef0_all.deb", arm[1].Filename())

	_, err = render.Packages(spec, l, version, "riscv64")
	assertCode(t, err, oserr.CodeUsage, `no architecture "riscv64"`)
}

func TestPackagesDependOnTheKernelTools(t *testing.T) {
	spec, l := fixture(t)
	before, err := render.Packages(spec, l, version, "arm64")
	require.NoError(t, err)
	beforeAmd, err := render.Packages(spec, l, version, "amd64")
	require.NoError(t, err)

	spec.Spec.KernelTools = map[string][]string{"arm64": {"libfoo"}}
	digest, err := release.SpecDigest(spec)
	require.NoError(t, err)
	l.Metadata.Spec = digest // the edit changed the spec the lock must name
	arm, err := render.Packages(spec, l, version, "arm64")
	require.NoError(t, err)
	assert.Len(t, arm[0].Depends, len(before[0].Depends)+1, "the arm64 base names its kernel tools")
	assert.Contains(t, arm[0].Depends, "libfoo (= 1.1-1)", "pinned to the lock's version")
	amd, err := render.Packages(spec, l, version, "amd64")
	require.NoError(t, err)
	assert.Len(t, amd[0].Depends, len(beforeAmd[0].Depends), "an architecture without tools is unchanged")
}

// TestSpecRejectsAlternatives guards pin, which reads a dependency's first
// word as its name and would drop the rest of "a | b".
func TestSpecRejectsAlternatives(t *testing.T) {
	for name, edit := range map[string][2]string{
		"base":        {"mawk,", "mawk | gawk,"},
		"metapackage": {"tools: [lvm2]", "tools: [lvm2 | thin-provisioning-tools]"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := release.Parse([]byte(strings.Replace(specYAML, edit[0], edit[1], 1)))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "is not a package name or a constrained one")
		})
	}
}

func TestDebVersion(t *testing.T) {
	for describe, want := range map[string]string{
		"v1.2.3":                        "1.2.3",
		"v1.2.3-4-gabcdef0-dirty":       "1.2.3-4-gabcdef0-dirty",
		"v1.2.3-dirty":                  "1.2.3-dirty",
		"v0.25.0-rc.5":                  "0.25.0~rc.5", // sorts below 0.25.0
		"v0.25.0-rc.5-3-gabcdef0":       "0.25.0~rc.5-3-gabcdef0",
		"v0.25.0-rc.5-3-gabcdef0-dirty": "0.25.0~rc.5-3-gabcdef0-dirty",
		"v1.0.0-rc-1":                   "1.0.0~rc-1",     // only the first hyphen; still below 1.0.0
		"587f4bbd":                      "0.0.0-587f4bbd", // a bare commit never sorts above a release
	} {
		assert.Equal(t, want, render.DebVersion(describe), describe)
	}
}

func TestPackagesRefusesAStaleLock(t *testing.T) {
	for name, tt := range map[string]struct {
		edit func(*release.Lock)
		want string
	}{
		"another spec": {func(l *release.Lock) { l.Metadata.Spec = "sha256:" + strings.Repeat("0", 64) }, "resolved from another spec"},
		"a group the lock lacks": {func(l *release.Lock) {
			l.Packages["arm64"] = slices.DeleteFunc(l.Packages["arm64"], func(p release.LockedPackage) bool { return p.Name == "nvke-node-tools" })
		}, "arm64 render entries are [nvke-node-base:arm64 nvke-node-kata:all]"},
	} {
		t.Run(name, func(t *testing.T) {
			spec, l := fixture(t)
			tt.edit(l)
			_, err := render.Packages(spec, l, version, "arm64")
			assertCode(t, err, oserr.CodeLockStale, tt.want)
		})
	}
}

// TestCommittedReleasesRender renders each committed spec from its lock, and
// pins every dependency the lock pins by version.
func TestCommittedReleasesRender(t *testing.T) {
	for _, series := range []string{"24.04", "26.04"} {
		t.Run(series, func(t *testing.T) {
			spec, err := release.Load(filepath.Join("..", "..", "release", series+".yaml"))
			require.NoError(t, err)
			raw, err := os.ReadFile(filepath.Join("..", "..", "release", series+".lock.yaml"))
			require.NoError(t, err)
			l, err := release.ParseLock(raw)
			require.NoError(t, err)
			for _, arch := range spec.Spec.Architectures {
				pkgs, err := render.Packages(spec, l, version, arch)
				require.NoError(t, err)
				for _, p := range pkgs {
					for _, dep := range p.Depends {
						if !strings.HasPrefix(dep, "nvke-agent") && !strings.HasPrefix(dep, "nvke-node-") {
							assert.Contains(t, dep, " (= ", "%s (%s): %s is not pinned", p.Name, arch, dep)
						}
					}
				}
			}
		})
	}
}

// nfpmBin returns the nfpm the Build tests run, or skips them.
func nfpmBin(t *testing.T) string {
	t.Helper()
	bin := os.Getenv(EnvNFPM)
	if bin == "" {
		t.Skipf("%s is not set; `make test` builds the pinned nfpm and sets it", EnvNFPM)
	}
	return bin
}

// TestBuild compares each deb's control file with its golden file, and proves
// a second render gives the same bytes, whatever SOURCE_DATE_EPOCH says.
func TestBuild(t *testing.T) {
	nfpm := nfpmBin(t)
	spec, l := fixture(t)
	pkgs, err := render.Packages(spec, l, version, "amd64")
	require.NoError(t, err)

	first := filepath.Join(t.TempDir(), "debs")
	paths, err := render.Build(context.Background(), runner.Exec{}, nfpm, first, pkgs)
	require.NoError(t, err)
	require.Len(t, paths, len(pkgs))
	for i, p := range pkgs {
		assert.Equal(t, filepath.Join(first, p.Name+"_1.2.3-4-gabcdef0_"+p.Arch+".deb"), paths[i])
		golden := filepath.Join("testdata", p.Name+".control")
		got := control(t, paths[i])
		if *update {
			require.NoError(t, os.WriteFile(golden, got, 0o644))
		}
		want, err := os.ReadFile(golden)
		require.NoError(t, err)
		assert.Equal(t, string(want), string(got), p.Name)
	}

	t.Setenv("SOURCE_DATE_EPOCH", "315532800")
	second := filepath.Join(t.TempDir(), "debs")
	again, err := render.Build(context.Background(), runner.Exec{}, nfpm, second, pkgs)
	require.NoError(t, err)
	for i := range paths {
		a, err := os.ReadFile(paths[i])
		require.NoError(t, err)
		b, err := os.ReadFile(again[i])
		require.NoError(t, err)
		assert.True(t, bytes.Equal(a, b), "%s differs between two renders", filepath.Base(paths[i]))
	}
}

func TestBuildRefuses(t *testing.T) {
	spec, l := fixture(t)
	pkgs, err := render.Packages(spec, l, version, "amd64")
	require.NoError(t, err)

	t.Run("an existing out", func(t *testing.T) {
		out := t.TempDir()
		_, err := render.Build(context.Background(), runner.Exec{}, "nfpm", out, pkgs)
		assertCode(t, err, oserr.CodeUsage, "already exists")
	})
	t.Run("no nfpm", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "debs")
		_, err := render.Build(context.Background(), runner.Exec{}, "nvke-no-such-nfpm", out, pkgs)
		assertCode(t, err, oserr.CodeInput, "render needs nfpm")
		assert.NoDirExists(t, out)
		entries, err := os.ReadDir(filepath.Dir(out))
		require.NoError(t, err)
		assert.Empty(t, entries, "a failed render leaves nothing beside out")
	})
	t.Run("nfpm fails", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "debs")
		fail := runner.Func(func(context.Context, runner.Cmd) ([]byte, error) { return nil, io.ErrUnexpectedEOF })
		_, err := render.Build(context.Background(), fail, "nfpm", out, pkgs)
		assertCode(t, err, oserr.CodeInternal, "building nvke-node-base with nfpm")
		assert.NoDirExists(t, out)
	})
	t.Run("a trailing slash on out", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "debs")
		ok := runner.Func(func(context.Context, runner.Cmd) ([]byte, error) { return nil, nil })
		paths, err := render.Build(context.Background(), ok, "nfpm", out+string(filepath.Separator), pkgs)
		require.NoError(t, err)
		assert.DirExists(t, out)
		assert.Equal(t, out, filepath.Dir(paths[0]))
		info, err := os.Stat(out)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o755), info.Mode().Perm(), "another user can read the debs")
	})
	t.Run("nfpm runs without SOURCE_DATE_EPOCH", func(t *testing.T) {
		t.Setenv("SOURCE_DATE_EPOCH", "315532800")
		out := filepath.Join(t.TempDir(), "debs")
		var calls int
		check := runner.Func(func(_ context.Context, c runner.Cmd) ([]byte, error) {
			calls++
			assert.NotNil(t, c.Env)
			for _, e := range c.Env {
				assert.False(t, strings.HasPrefix(e, "SOURCE_DATE_EPOCH="), e)
			}
			return nil, nil
		})
		_, err := render.Build(context.Background(), check, "nfpm", out, pkgs)
		require.NoError(t, err)
		assert.Equal(t, len(pkgs), calls)
	})
}

// control returns the control file of the deb at path.
func control(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	member := arMember(t, raw, "control.tar.gz")
	gz, err := gzip.NewReader(bytes.NewReader(member))
	require.NoError(t, err)
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		require.NoError(t, err, "no ./control in %s", path)
		if h.Name == "./control" {
			data, err := io.ReadAll(tr)
			require.NoError(t, err)
			return data
		}
	}
}

// arMember returns the named member of an ar archive.
func arMember(t *testing.T, raw []byte, name string) []byte {
	t.Helper()
	require.True(t, bytes.HasPrefix(raw, []byte("!<arch>\n")), "not an ar archive")
	for off := 8; off+60 <= len(raw); {
		header := raw[off : off+60]
		size, err := strconv.Atoi(strings.TrimSpace(string(header[48:58])))
		require.NoError(t, err)
		body := raw[off+60 : off+60+size]
		if strings.TrimRight(strings.TrimSpace(string(header[:16])), "/") == name {
			return body
		}
		off += 60 + size + size%2
	}
	t.Fatalf("no %s in the archive", name)
	return nil
}

func assertCode(t *testing.T, err error, code oserr.Code, want string) {
	t.Helper()
	var coded *oserr.Error
	require.ErrorAs(t, err, &coded)
	assert.Equal(t, code, coded.Code)
	assert.Contains(t, err.Error(), want)
}
