// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package lock

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
)

const (
	sumA  = "ecdb6e87f94d9a9c5aa51e89c8b635b1f364476f318a92782b46542407627745"
	sumB  = "1b0a704dde8bff7924c6f1a6d76d877ffb521c2b771bfc444e3b251848c51c16"
	image = "docker.io/library/ubuntu@sha256:" + sumB
)

const specYAML = `apiVersion: nvke.dev/v1
kind: Release
metadata: {name: nvke-node, series: resolute}
spec:
  architectures: [amd64, arm64]
  inputs:
    ubuntu: {pockets: [release, updates], components: [main]}
    local: [{name: nvke, path: out/debs}]
    locks: [packages/doca/lock, packages/kubeadm-distro/lock]
    prefer: [{source: lock/doca, packages: [libibverbs1]}]
  kernel: {amd64: linux-nvidia, arm64: linux-nvidia-64k}
  bootloader: {amd64: [grub-efi-amd64-signed], arm64: [grub-efi-arm64-signed]}
  packages:
    base: {name: nvke-node-base, depends: [ubuntu-minimal, nvke-agent], conflicts: [snapd]}
  metapackages: {kata: ["erofs-utils (>= 1.8.2)"]}
  patch: {}
  verify: {foreignPackages: fail}
  layouts:
    - name: lvm
    - name: lvm-luks
      depends: ["cryptsetup (>= 2:2.7)"]
`

// fake answers each request from a table keyed by the package that makes the
// request distinct: the layout's request package, or a catalog deb.
type fake struct {
	t        *testing.T
	required []string
	names    map[string][]string
	answers  map[string][]Resolved
	drops    map[string][]string // request name -> packages apt leaves out with it
	base     []Resolved
	requests [][]string
	render   []string
}

func (f *fake) Open(_ context.Context, _ string, sources []Source) (Session, error) {
	render := sources[len(sources)-1]
	require.Equal(f.t, "render", render.Origin)
	f.render = render.Stanzas
	return f, nil
}

func (f *fake) Version() string              { return "3.2.1" }
func (f *fake) Required() []string           { return f.required }
func (f *fake) Names(origin string) []string { return f.names[origin] }
func (f *fake) Close() error                 { return nil }

func (f *fake) Resolve(_ context.Context, names []string) ([]Resolved, error) {
	f.requests = append(f.requests, names)
	out := slices.Clone(f.base)
	for _, n := range names {
		if strings.HasPrefix(n, requestPrefix) {
			out = append(out, Resolved{Name: n, Arch: "all", Version: "0", Origin: "render"})
		}
		out = append(out, f.answers[n]...)
	}
	for _, n := range names {
		out = slices.DeleteFunc(out, func(r Resolved) bool { return slices.Contains(f.drops[n], r.Name) })
	}
	return out, nil
}

func ubuntu(name, version string) Resolved {
	return Resolved{Name: name, Arch: "amd64", Version: version, Origin: "ubuntu", Size: 10, SHA256: sumA, Filename: "pool/main/" + name + ".deb"}
}

func setup(t *testing.T) (*release.Release, Options, *fake) {
	t.Helper()
	root := t.TempDir()
	for path, body := range map[string]string{
		"packages/doca/lock/3.5.0.lock":                   "artifact libibverbs1 26.04 amd64 " + sumB + " https://example/x.deb\n",
		"packages/doca/lock/README.md":                    "not a lock\n",
		"packages/kubeadm-distro/lock/amd64/v1.37.2.lock": "kubeadm v1.37.2\n",
	} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, filepath.Dir(path)), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(body), 0o644))
	}
	spec, err := release.Parse([]byte(specYAML))
	require.NoError(t, err)
	f := &fake{
		t:        t,
		required: []string{"bash"},
		base: []Resolved{
			ubuntu("bash", "5.2-1"),
			{Name: "nvke-node-base", Arch: "amd64", Version: "0", Origin: "render", Size: 1, SHA256: placeholderSHA256},
			{Name: "nvke-node-kata", Arch: "all", Version: "0", Origin: "render", Size: 1, SHA256: placeholderSHA256},
			{Name: "nvke-agent", Arch: "amd64", Version: "0.25.0-3-gabc", Origin: "local/nvke", Size: 5, SHA256: sumA},
			// The component lock names this deb's hash, so it is pinned in full.
			{Name: "libibverbs1", Arch: "amd64", Version: "2607.0.8-1", Origin: "lock/doca", Size: 7, SHA256: sumB, Also: []string{"ubuntu"}},
			ubuntu("conntrack", "1:1.4.8-2"),
		},
		names: map[string][]string{"lock/kubeadm-distro": {"nvke-kubeadm-distro-1.37.2"}},
		answers: map[string][]Resolved{
			RequestPackage("lvm-luks"): {ubuntu("cryptsetup", "2:2.7.5-1")},
			"nvke-kubeadm-distro-1.37.2": {{
				Name: "nvke-kubeadm-distro-1.37.2", Arch: "amd64", Version: "2", Origin: "lock/kubeadm-distro", Size: 9, SHA256: sumA,
			}},
		},
	}
	o := Options{
		Root: root, Archive: DefaultArchive, Snapshot: "20261119T000000Z", Resolver: f, Image: image, Archs: []string{"amd64"},
		Debs: map[string][]string{"local/nvke": {"x"}, "lock/doca": {"x"}, "lock/kubeadm-distro": {"x"}},
	}
	return spec, o, f
}

func byName(pkgs []release.LockedPackage) map[string]release.LockedPackage {
	out := map[string]release.LockedPackage{}
	for _, p := range pkgs {
		out[p.Name] = p
	}
	return out
}

func TestResolve(t *testing.T) {
	spec, o, f := setup(t)
	l, err := Resolve(context.Background(), spec, o)
	require.NoError(t, err)

	assert.Equal(t, "3.2.1", l.Metadata.Resolver.Version)
	paths := make([]string, len(l.Inputs.Locks))
	for i, f := range l.Inputs.Locks {
		paths[i] = f.Path
		assert.Len(t, f.SHA256, 64)
	}
	assert.Equal(t, []string{"packages/doca/lock/3.5.0.lock", "packages/kubeadm-distro/lock/amd64/v1.37.2.lock"}, paths, "READMEs are not inputs")

	got := byName(l.Packages["amd64"])
	// Every layout installs bash; only lvm-luks installs cryptsetup.
	assert.Nil(t, got["bash"].Layouts)
	assert.Equal(t, []string{"lvm-luks"}, got["cryptsetup"].Layouts)
	// Pin classes.
	assert.Equal(t, release.LockedPackage{Name: "bash", Arch: "amd64", Version: "5.2-1", Origin: "ubuntu", Size: 10, SHA256: sumA, Filename: "pool/main/bash.deb"}, got["bash"])
	assert.Equal(t, release.LockedPackage{Name: "nvke-agent", Arch: "amd64", Origin: "local/nvke"}, got["nvke-agent"])
	assert.Equal(t, release.LockedPackage{Name: "nvke-node-base", Arch: "amd64", Origin: "render"}, got["nvke-node-base"], "the base is built per architecture")
	assert.Equal(t, release.LockedPackage{Name: "libibverbs1", Arch: "amd64", Version: "2607.0.8-1", Origin: "lock/doca", Size: 7, SHA256: sumB}, got["libibverbs1"])
	assert.Equal(t, release.LockedPackage{
		Name: "nvke-kubeadm-distro-1.37.2", Arch: "amd64", Version: "2", Origin: "lock/kubeadm-distro",
		Component: "kubernetes", Stream: "kubernetes/1.37.2",
	}, got["nvke-kubeadm-distro-1.37.2"])

	// Each request carries the base, which names the kernel and the boot
	// packages, the required set and a layout's request package, which depends
	// on the layout's depends as written. The request packages are not in the lock.
	for _, r := range f.requests {
		assert.Subset(t, r, []string{"nvke-node-base", "bash"})
		assert.NotContains(t, r, "linux-nvidia", "the base names it")
		assert.True(t, slices.ContainsFunc(r, func(n string) bool { return strings.HasPrefix(n, requestPrefix) }))
	}
	assert.Contains(t, f.render, stanza(RequestPackage("lvm-luks"), "all", []string{"cryptsetup (>= 2:2.7)"}, nil))
	assert.NotContains(t, got, RequestPackage("lvm"))

	var buf bytes.Buffer
	require.NoError(t, release.WriteLock(&buf, l))
	_, err = release.ParseLockStrict(buf.Bytes())
	require.NoError(t, err)
}

func TestResolveFailures(t *testing.T) {
	tests := []struct {
		name string
		edit func(*release.Release, *Options, *fake)
		code oserr.Code
		want string
	}{
		{"missing debs", func(_ *release.Release, o *Options, _ *fake) { delete(o.Debs, "lock/doca") }, oserr.CodeInputMissing, "no debs for lock/doca"},
		{"missing lock dir", func(s *release.Release, _ *Options, _ *fake) {
			s.Spec.Inputs.Locks = append(s.Spec.Inputs.Locks, "packages/gone/lock")
		}, oserr.CodeInputMissing, "packages/gone/lock"},
		{"arch the spec lacks", func(_ *release.Release, o *Options, _ *fake) { o.Archs = []string{"riscv64"} }, oserr.CodeUsage, "does not build riscv64"},
		{"collision not preferred", func(s *release.Release, _ *Options, _ *fake) { s.Spec.Inputs.Prefer = nil }, oserr.CodeLockConflict, "libibverbs1 (from lock/doca, also in ubuntu)"},
		{"collision between our inputs", func(_ *release.Release, _ *Options, f *fake) {
			f.base[4].Also = []string{"local/nvke", "ubuntu"}
		}, oserr.CodeLockConflict, "also in local/nvke, ubuntu"},
		{"layouts disagree", func(_ *release.Release, _ *Options, f *fake) {
			f.answers[RequestPackage("lvm-luks")] = append(f.answers[RequestPackage("lvm-luks")], ubuntu("bash", "5.3-1"))
		}, oserr.CodeLockConflict, "bash:amd64 is 5.2-1"},
		{"catalog needs more", func(_ *release.Release, _ *Options, f *fake) {
			f.answers["nvke-kubeadm-distro-1.37.2"] = append(f.answers["nvke-kubeadm-distro-1.37.2"], ubuntu("containerd", "2.2.0-1"))
		}, oserr.CodeLockUnresolvable, "needs packages the base does not install in layout lvm: containerd"},
		{"catalog needs what only another layout installs", func(_ *release.Release, _ *Options, f *fake) {
			f.answers["nvke-kubeadm-distro-1.37.2"] = append(f.answers["nvke-kubeadm-distro-1.37.2"], ubuntu("cryptsetup", "2:2.7.5-1"))
		}, oserr.CodeLockUnresolvable, "in layout lvm: cryptsetup"},
		{"catalog changes a layout's package", func(_ *release.Release, _ *Options, f *fake) {
			f.answers["nvke-kubeadm-distro-1.37.2"] = append(f.answers["nvke-kubeadm-distro-1.37.2"], ubuntu("conntrack", "1:1.4.9-1"))
		}, oserr.CodeLockConflict, "needs conntrack 1:1.4.9-1 from ubuntu, but layout lvm locks 1:1.4.8-2 from ubuntu"},
		{"catalog drops a layout's package", func(_ *release.Release, _ *Options, f *fake) {
			f.drops = map[string][]string{"nvke-kubeadm-distro-1.37.2": {"conntrack"}}
		}, oserr.CodeLockConflict, "nvke-kubeadm-distro-1.37.2 leaves out conntrack, which layout lvm locks"},
		{"catalog collision", func(_ *release.Release, _ *Options, f *fake) {
			f.answers["nvke-kubeadm-distro-1.37.2"][0].Also = []string{"local/nvke"}
		}, oserr.CodeLockConflict, "nvke-kubeadm-distro-1.37.2 (from lock/kubeadm-distro, also in local/nvke)"},
		{"catalog deb for an unlocked stream", func(_ *release.Release, _ *Options, f *fake) {
			f.names["lock/kubeadm-distro"] = append(f.names["lock/kubeadm-distro"], "nvke-kubeadm-distro-1.34.9")
		}, oserr.CodeUsage, "has no 1.34.9 lock for amd64, but deb nvke-kubeadm-distro-1.34.9 was supplied"},
		{"catalog deb missing for a locked stream", func(_ *release.Release, _ *Options, f *fake) {
			f.names["lock/kubeadm-distro"] = nil
		}, oserr.CodeInputMissing, "locks 1.37.2 for amd64, but no deb for it was supplied"},
		{"deb a component lock pins does not match", func(_ *release.Release, _ *Options, f *fake) {
			f.base[4].SHA256 = sumA
		}, oserr.CodeInputMoved, "libibverbs1 2607.0.8-1 (amd64) matches no hash lock/doca pins"},
		{"mirrors", func(s *release.Release, _ *Options, _ *fake) {
			s.Spec.Inputs.Mirrors = []release.Mirror{{Name: "x", URL: "https://example", Suite: "s", Keyring: "k.gpg"}}
		}, oserr.CodeUnsupported, "#2212"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, o, f := setup(t)
			tt.edit(spec, &o, f)
			_, err := Resolve(context.Background(), spec, o)
			var coded *oserr.Error
			require.ErrorAs(t, err, &coded)
			assert.Equal(t, tt.code, coded.Code)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestCatalogWithStream(t *testing.T) {
	spec, o, f := setup(t)
	for _, v := range []string{"v1.36.3", "v3.30.1"} {
		require.NoError(t, os.WriteFile(filepath.Join(o.Root, "packages/kubeadm-distro/lock/amd64", v+".lock"), []byte("x\n"), 0o644))
	}
	f.names["lock/kubeadm-distro"] = []string{"nvke-kubeadm-distro-1.36.3", "nvke-kubeadm-distro-1.37.2"}
	f.names["lock/kubeadm-distro"] = append(f.names["lock/kubeadm-distro"], "nvke-cni-calico-images-3.30.1")
	f.answers["nvke-kubeadm-distro-1.36.3"] = []Resolved{{Name: "nvke-kubeadm-distro-1.36.3", Arch: "amd64", Version: "2", Origin: "lock/kubeadm-distro"}}
	f.answers["nvke-cni-calico-images-3.30.1"] = []Resolved{{Name: "nvke-cni-calico-images-3.30.1", Arch: "amd64", Version: "1", Origin: "lock/kubeadm-distro"}}
	l, err := Resolve(context.Background(), spec, o)
	require.NoError(t, err)
	got := byName(l.Packages["amd64"])
	assert.Equal(t, "calico/3.30.1", got["nvke-cni-calico-images-3.30.1"].Stream)
	// A CNI deb resolves next to the newest Kubernetes stream.
	for _, r := range f.requests {
		if slices.Contains(r, "nvke-cni-calico-images-3.30.1") {
			assert.Contains(t, r, "nvke-kubeadm-distro-1.37.2")
			assert.NotContains(t, r, "nvke-kubeadm-distro-1.36.3")
		}
	}
}

func TestRender(t *testing.T) {
	spec, err := release.Parse([]byte(specYAML))
	require.NoError(t, err)
	got := Render(spec, "amd64")
	require.Len(t, got, 2)
	assert.Contains(t, got[0], "Package: nvke-node-base\n")
	assert.Equal(t, "amd64", Field(got[0], "Architecture"), "the base is per architecture")
	assert.Contains(t, got[0], "Depends: ubuntu-minimal, nvke-agent, linux-nvidia, grub-efi-amd64-signed, nvke-node-kata\n")
	assert.Contains(t, got[0], "Conflicts: snapd\n")
	assert.Contains(t, got[0], "Filename: ./nvke-node-base_0_amd64.deb\n")
	assert.Contains(t, got[1], "Package: nvke-node-kata\n")
	assert.Contains(t, got[1], "Depends: erofs-utils (>= 1.8.2)\n")
	assert.Equal(t, "all", Field(got[1], "Architecture"))

	arm := Render(spec, "arm64")
	assert.Equal(t, "arm64", Field(arm[0], "Architecture"))
	assert.Contains(t, arm[0], "Depends: ubuntu-minimal, nvke-agent, linux-nvidia-64k, grub-efi-arm64-signed, nvke-node-kata\n")
}

func TestRenderDependsOnTheKernelTools(t *testing.T) {
	spec, err := release.Parse([]byte(specYAML))
	require.NoError(t, err)
	spec.Spec.KernelTools = map[string][]string{"amd64": {"linux-tools-nvidia"}}
	assert.Contains(t, Render(spec, "amd64")[0], "linux-nvidia, grub-efi-amd64-signed, linux-tools-nvidia, nvke-node-kata\n")
	assert.Contains(t, Render(spec, "arm64")[0], "linux-nvidia-64k, grub-efi-arm64-signed, nvke-node-kata\n", "an architecture without tools is unchanged")
}

func TestCombine(t *testing.T) {
	spec, o, _ := setup(t)
	amd64, err := Resolve(context.Background(), spec, o)
	require.NoError(t, err)
	arm64 := func() *release.Lock {
		l := *amd64
		l.Packages = map[string][]release.LockedPackage{
			"arm64": {{Name: "bash", Arch: "arm64", Version: "5.2-1", Origin: "ubuntu", Size: 1, SHA256: sumA, Filename: "pool/b.deb"}},
		}
		return &l
	}

	combined, err := Combine(spec, map[string]*release.Lock{"amd64": amd64, "arm64": arm64()})
	require.NoError(t, err)
	assert.Equal(t, amd64.Packages["amd64"], combined.Packages["amd64"])
	assert.Equal(t, arm64().Packages["arm64"], combined.Packages["arm64"])
	assert.Equal(t, amd64.Metadata, combined.Metadata)

	stale := arm64()
	stale.Metadata.Spec = "sha256:" + sumB
	bothStale := func(l *release.Lock) *release.Lock {
		c := *l
		c.Metadata.Spec = "sha256:" + sumB
		return &c
	}
	otherResolver := arm64()
	otherResolver.Metadata.Resolver.Version += "-other"
	empty := arm64()
	empty.Packages = map[string][]release.LockedPackage{}
	for name, tc := range map[string]struct {
		parts map[string]*release.Lock
		want  string
	}{
		"another spec":            {map[string]*release.Lock{"amd64": amd64, "arm64": stale}, "arm64 lock was resolved from another spec"},
		"both from another spec":  {map[string]*release.Lock{"amd64": bothStale(amd64), "arm64": stale}, "amd64 lock was resolved from another spec"},
		"another resolver":        {map[string]*release.Lock{"amd64": amd64, "arm64": otherResolver}, "resolved from other inputs"},
		"an architecture missing": {map[string]*release.Lock{"amd64": amd64}, "no lock for arm64"},
		"a part without its arch": {map[string]*release.Lock{"amd64": amd64, "arm64": empty}, "has no arm64 packages"},
		"an unknown architecture": {map[string]*release.Lock{"amd64": amd64, "arm64": arm64(), "riscv64": arm64()}, "riscv64 is not an architecture"},
		"nothing":                 {map[string]*release.Lock{}, "no locks to combine"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Combine(spec, tc.parts)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestMergeKeepsOtherArchitectures(t *testing.T) {
	spec, o, _ := setup(t)
	amd64, err := Resolve(context.Background(), spec, o)
	require.NoError(t, err)
	arm64 := []release.LockedPackage{{Name: "bash", Arch: "arm64", Version: "5.2-1", Origin: "ubuntu", Size: 1, SHA256: sumA, Filename: "pool/b.deb"}}
	base := func() *release.Lock {
		b := *amd64
		b.Packages = map[string][]release.LockedPackage{"arm64": slices.Clone(arm64), "riscv64": slices.Clone(arm64)}
		return &b
	}
	merged, kept, missing, err := Merge(spec, base(), amd64)
	require.NoError(t, err)
	assert.Equal(t, []string{"arm64"}, kept)
	assert.Empty(t, missing)
	assert.Equal(t, []string{"amd64", "arm64"}, slices.Sorted(maps.Keys(merged.Packages)), "an architecture the spec dropped goes")

	t.Run("arch all differs", func(t *testing.T) {
		b := base()
		b.Packages["arm64"] = append(b.Packages["arm64"], release.LockedPackage{Name: "nvke-node-kata", Arch: "all", Origin: "local/nvke"})
		_, _, _, err := Merge(spec, b, amd64)
		require.ErrorContains(t, err, "nvke-node-kata:all")
	})
	t.Run("arch all bytes differ", func(t *testing.T) {
		b, fresh := base(), *amd64
		all := release.LockedPackage{Name: "tzdata", Arch: "all", Version: "1", Origin: "ubuntu", Size: 1, SHA256: sumA, Filename: "pool/t.deb"}
		fresh.Packages = map[string][]release.LockedPackage{"amd64": {all}}
		all.SHA256 = sumB
		b.Packages["arm64"] = append(b.Packages["arm64"], all)
		_, _, _, err := Merge(spec, b, &fresh)
		require.ErrorContains(t, err, "tzdata:all")
	})
	// arm64 resolved from other inputs is stale, so it goes rather than stays.
	for name, change := range map[string]func(*release.Lock){
		"snapshot moved":         func(b *release.Lock) { b.Inputs.Ubuntu.Snapshot = "20200101T000000Z" },
		"spec changed":           func(b *release.Lock) { b.Metadata.Spec = "sha256:" + sumB },
		"component lock changed": func(b *release.Lock) { b.Inputs.Locks = []release.LockedFile{{Path: "x/v1.lock", SHA256: sumB}} },
		"resolver changed":       func(b *release.Lock) { b.Metadata.Resolver.Version = "0.0" },
	} {
		t.Run(name, func(t *testing.T) {
			b := base()
			change(b)
			merged, kept, missing, err := Merge(spec, b, amd64)
			require.NoError(t, err)
			assert.Empty(t, kept)
			assert.Equal(t, []string{"arm64"}, missing)
			assert.NotContains(t, merged.Packages, "arm64")
		})
	}
	t.Run("first lock of one architecture", func(t *testing.T) {
		_, kept, missing, err := Merge(spec, nil, amd64)
		require.NoError(t, err)
		assert.Empty(t, kept)
		assert.Equal(t, []string{"arm64"}, missing)
	})
}

// TestCommittedLockInputs runs offline in the gate: a component lock change
// must come with a relock, or every later image build fails lock-check.
func TestCommittedLockInputs(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	specs, err := filepath.Glob(filepath.Join(root, "os-image", "release", "*.*.yaml"))
	require.NoError(t, err)
	for _, path := range specs {
		if strings.HasSuffix(path, ".lock.yaml") {
			continue
		}
		t.Run(filepath.Base(path), func(t *testing.T) {
			spec, err := release.Load(path)
			require.NoError(t, err)
			data, err := os.ReadFile(strings.TrimSuffix(path, ".yaml") + ".lock.yaml")
			require.NoError(t, err)
			committed, err := release.ParseLockStrict(data)
			require.NoError(t, err)
			files, err := ComponentFiles(root, spec.Spec.Inputs.Locks)
			require.NoError(t, err)
			assert.Empty(t, diffFiles(committed.Inputs.Locks, files), "component locks changed; run make -C os-image lock")
		})
	}
}

func TestCheck(t *testing.T) {
	spec, o, f := setup(t)
	committed, err := Resolve(context.Background(), spec, o)
	require.NoError(t, err)
	// The fixtures resolve amd64; --arch keeps Check to it, beside a committed arm64.
	committed.Packages["arm64"] = []release.LockedPackage{{Name: "bash", Arch: "arm64", Version: "1", Origin: "ubuntu", Size: 1, SHA256: sumA, Filename: "p"}}
	require.NoError(t, Check(context.Background(), spec, o, committed))

	t.Run("spec changed", func(t *testing.T) {
		edited := *spec
		edited.Spec.Kernel = map[string]string{"amd64": "linux-generic", "arm64": "linux-nvidia-64k"}
		err := Check(context.Background(), &edited, o, committed)
		assertCode(t, err, oserr.CodeLockStale, "the spec changed")
	})
	t.Run("component lock moved", func(t *testing.T) {
		path := filepath.Join(o.Root, "packages/kubeadm-distro/lock/amd64/v1.37.2.lock")
		require.NoError(t, os.WriteFile(path, []byte("kubeadm v1.37.3\n"), 0o644))
		defer func() { require.NoError(t, os.WriteFile(path, []byte("kubeadm v1.37.2\n"), 0o644)) }()
		err := Check(context.Background(), spec, o, committed)
		assertCode(t, err, oserr.CodeInputMoved, "changed packages/kubeadm-distro/lock/amd64/v1.37.2.lock")
	})
	t.Run("upstream changed", func(t *testing.T) {
		f.base[0] = ubuntu("bash", "5.2-2")
		defer func() { f.base[0] = ubuntu("bash", "5.2-1") }()
		err := Check(context.Background(), spec, o, committed)
		assertCode(t, err, oserr.CodeLockStale, `amd64: bash:amd64 version "5.2-1" -> "5.2-2"`)
	})
	t.Run("partial lock", func(t *testing.T) {
		partial := *committed
		partial.Packages = map[string][]release.LockedPackage{"amd64": committed.Packages["amd64"]}
		err := Check(context.Background(), spec, o, &partial)
		assertCode(t, err, oserr.CodeLockStale, "the lock has no arm64 packages; relock arm64")
	})
}

func TestDiff(t *testing.T) {
	a := &release.Lock{Packages: map[string][]release.LockedPackage{"amd64": {
		{Name: "gone", Arch: "amd64", Version: "1"},
		{Name: "same", Arch: "amd64", Version: "1"},
		{Name: "moved", Arch: "amd64", Version: "1", Layouts: []string{"lvm"}},
	}}}
	b := &release.Lock{Packages: map[string][]release.LockedPackage{"amd64": {
		{Name: "new", Arch: "amd64", Version: "2"},
		{Name: "same", Arch: "amd64", Version: "1"},
		{Name: "moved", Arch: "amd64", Version: "1"},
	}}}
	assert.Equal(t, []string{
		"  amd64: removed gone:amd64 1",
		`  amd64: moved:amd64 layouts "lvm" -> ""`,
		"  amd64: added new:amd64 2",
	}, Diff(a, b))
}

func assertCode(t *testing.T, err error, code oserr.Code, want string) {
	t.Helper()
	var coded *oserr.Error
	require.ErrorAs(t, err, &coded)
	assert.Equal(t, code, coded.Code)
	assert.Contains(t, err.Error(), want)
}

func TestField(t *testing.T) {
	st := "Package: a\nVersion: 1:2.0\nDepends: b,\n c\n"
	assert.Equal(t, "a", Field(st, "Package"))
	assert.Equal(t, "1:2.0", Field(st, "Version"))
	assert.Empty(t, Field(st, "Provides"))
	assert.True(t, strings.HasPrefix(Field(st, "Depends"), "b,"))
}

func TestResolveNeedsKernelAndBootloader(t *testing.T) {
	spec, o, _ := setup(t)
	for name, edit := range map[string]func(*release.Release){
		"no kernel":     func(s *release.Release) { s.Spec.Kernel = map[string]string{"arm64": "linux-nvidia-64k"} },
		"no bootloader": func(s *release.Release) { s.Spec.Bootloader = map[string][]string{} },
	} {
		t.Run(name, func(t *testing.T) {
			edited := *spec
			edit(&edited)
			_, err := Resolve(context.Background(), &edited, o)
			assertCode(t, err, oserr.CodeUsage, "spec has no kernel or bootloader for amd64")
		})
	}
}
