// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const valid = `apiVersion: nvke.dev/v1
kind: Release
metadata:
  name: nvke-node
  series: noble
spec:
  architectures: [amd64, arm64]
  inputs:
    ubuntu:
      pockets: [release, updates, security]
      components: [main, universe]
    mirrors:
      - {name: doca, url: "https://linux.mellanox.com/public/repo/doca/3.5.0/ubuntu24.04/", suite: ./, keyring: keyrings/doca.gpg}
    local:
      - {name: nvke, path: out/debs}
    locks: [os-image/packages/spire-agent/lock]
    prefer:
      - {source: mirror/doca, packages: [libibverbs1, ibverbs-providers]}
  kernel:
    amd64: linux-nvidia
    arm64: linux-nvidia-64k
  bootloader:
    amd64: [grub-efi-amd64-signed, shim-signed]
    arm64: [grub-efi-arm64-signed, shim-signed]
  pointer:
    name: nvke-release
    sources: {mirrorList: /etc/nvke/apt-mirrors.txt, components: [main, security, kubernetes]}
    pins: [{component: kubernetes, priority: 90}]
    keys: {current: keys/nvke-archive-2026.pub}
    apt: {installRecommends: false, checkValidUntil: false, checkDate: false}
  packages:
    base:
      name: nvke-node-base
      depends: [ubuntu-server-minimal, nvke-agent]
      conflicts: [snapd]
    components:
      storage: {provides: nvke-node-storage, default: nvke-node-storage-lvm, alternatives: [nvke-node-storage-lvm-luks]}
  metapackages:
    kata: ["erofs-utils (>= 1.8.2)"]
  patch:
    exclude: ["linux-*", rdma-core]
  verify:
    foreignPackages: fail
    allowForeign: ["nvidia-*"]
    components: {kubernetes: installed-stream}
  layouts:
    - name: lvm
    - name: lvm-luks
      depends: [cryptsetup]
`

func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		old     string // replaced in valid; empty keeps valid as is
		new     string
		wantErr []string // substrings of the error
	}{
		{name: "valid"},
		{name: "unknown apiVersion", old: "nvke.dev/v1", new: "nvke.dev/v2", wantErr: []string{"want apiVersion nvke.dev/v1"}},
		{name: "wrong kind", old: "kind: Release", new: "kind: Lock", wantErr: []string{"want apiVersion nvke.dev/v1 and kind Release"}},
		{name: "unknown field", old: "  series: noble", new: "  series: noble\n  version: 1.0.0", wantErr: []string{`unknown field "metadata.version"`}},
		{name: "snapshot is the lock's", old: "      pockets:", new: "      snapshot: 20261119T000000Z\n      pockets:", wantErr: []string{`unknown field "spec.inputs.ubuntu.snapshot"`}},
		{name: "duplicate field", old: "  series: noble", new: "  series: noble\n  series: resolute", wantErr: []string{`"series" already set`}},
		{name: "case variant of a field", old: "  series: noble", new: "  series: noble\n  Series: jammy", wantErr: []string{`unknown field "metadata.Series"`}},
		{name: "case variant of apiVersion", old: "apiVersion: nvke.dev/v1", new: "ApiVersion: nvke.dev/v1", wantErr: []string{`unknown field "ApiVersion"`}},
		{name: "case variant in a list", old: "    - name: lvm\n", new: "    - Name: lvm\n", wantErr: []string{`unknown field "spec.layouts[0].Name"`}},
		{name: "second document", old: "      depends: [cryptsetup]\n", new: "      depends: [cryptsetup]\n---\nkind: [unclosed\n", wantErr: []string{"a spec is a single YAML document"}},
		{name: "second valid document", old: "      depends: [cryptsetup]\n", new: "      depends: [cryptsetup]\n---\nkind: Release\n", wantErr: []string{"a spec is a single YAML document"}},
		{name: "unknown series", old: "series: noble", new: "series: jammy", wantErr: []string{`no registered builder produces series "jammy"`}},
		{name: "unknown architecture", old: "[amd64, arm64]", new: "[amd64, riscv64]", wantErr: []string{"no registered builder", `no kernel for architecture "riscv64"`, `"arm64" is not one of the spec's architectures`}},
		{name: "unknown layout", old: "    - name: lvm\n", new: "    - name: zfs\n", wantErr: []string{"no registered builder"}},
		{name: "duplicate layout", old: "    - name: lvm-luks", new: "    - name: lvm", wantErr: []string{`spec.layouts: "lvm" is listed twice`}},
		{name: "no layouts", old: "  layouts:\n    - name: lvm\n    - name: lvm-luks\n      depends: [cryptsetup]\n", new: "", wantErr: []string{"spec.layouts: must not be empty"}},
		{name: "missing kernel", old: "    arm64: linux-nvidia-64k\n", new: "", wantErr: []string{`no kernel for architecture "arm64"`}},
		{name: "kernel tools", old: "  bootloader:\n", new: "  kernelTools:\n    amd64: [linux-tools-nvidia]\n  bootloader:\n"},
		{name: "kernel tools for another architecture", old: "  bootloader:\n", new: "  kernelTools:\n    riscv64: [linux-tools-riscv64]\n  bootloader:\n", wantErr: []string{`spec.kernelTools: "riscv64" is not one of`}},
		{name: "empty kernel tools", old: "  bootloader:\n", new: "  kernelTools:\n    amd64: []\n  bootloader:\n", wantErr: []string{"spec.kernelTools.amd64: must not be empty"}},
		{name: "missing bootloader", old: "    arm64: [grub-efi-arm64-signed, shim-signed]\n", new: "", wantErr: []string{`spec.bootloader: no packages for architecture "arm64"`}},
		{name: "bootloader for another architecture", old: "    arm64: [grub-efi-arm64-signed, shim-signed]\n", new: "    arm64: [grub-efi-arm64-signed, shim-signed]\n    riscv64: [grub-efi-riscv64]\n", wantErr: []string{`spec.bootloader: "riscv64" is not one of`}},
		{name: "empty bootloader", old: "[grub-efi-amd64-signed, shim-signed]", new: "[]", wantErr: []string{"spec.bootloader.amd64: must not be empty"}},
		{name: "unknown pocket", old: "[release, updates, security]", new: "[release, proposed-updates]", wantErr: []string{`"proposed-updates" is not one of`}},
		{name: "pockets without release", old: "[release, updates, security]", new: "[updates]", wantErr: []string{"must include release"}},
		{name: "components without main", old: "[main, universe]", new: "[universe]", wantErr: []string{"must include main"}},
		{name: "duplicate component", old: "[main, universe]", new: "[main, main]", wantErr: []string{`"main" is listed twice`}},
		{name: "mirror over http", old: "https://linux", new: "http://linux", wantErr: []string{"is not an https URL"}},
		{name: "local and mirror share a name", old: "{name: nvke, path", new: "{name: doca, path", wantErr: []string{`"doca" is listed twice`}},
		{name: "lock outside the repository", old: "[os-image/packages/spire-agent/lock]", new: "[../lock]", wantErr: []string{`"../lock" is not a clean relative path`}},
		{name: "absolute lock", old: "[os-image/packages/spire-agent/lock]", new: "[/lock]", wantErr: []string{"is not a clean relative path"}},
		{name: "prefer a lock", old: "{source: mirror/doca", new: "{source: lock/spire-agent"},
		{name: "prefer a local input", old: "{source: mirror/doca", new: "{source: local/nvke"},
		{name: "prefer an unknown input", old: "{source: mirror/doca", new: "{source: mirror/other", wantErr: []string{`spec.inputs.prefer[0].source: "mirror/other" is not one of the spec's inputs`}},
		{name: "prefer the archive", old: "{source: mirror/doca", new: "{source: ubuntu", wantErr: []string{`"ubuntu" is not one of the spec's inputs`}},
		{name: "prefer nothing", old: "packages: [libibverbs1, ibverbs-providers]}", new: "packages: []}", wantErr: []string{"spec.inputs.prefer[0].packages: must not be empty"}},
		{name: "prefer a glob", old: "[libibverbs1, ibverbs-providers]", new: "[\"libibverbs*\"]", wantErr: []string{`"libibverbs*" is not a package name`}},
		{name: "prefer a name twice", old: "      - {source: mirror/doca, packages: [libibverbs1, ibverbs-providers]}\n", new: "      - {source: mirror/doca, packages: [libibverbs1]}\n      - {source: local/nvke, packages: [libibverbs1]}\n", wantErr: []string{`spec.inputs.prefer[1].packages: "libibverbs1" is already preferred`}},
		{name: "two locks with one origin", old: "[os-image/packages/spire-agent/lock]", new: "[os-image/packages/spire-agent/lock, vendor/spire-agent/lock]", wantErr: []string{"spec.inputs.locks[1]: lock/spire-agent is already an input"}},
		{name: "pin on a missing component", old: "{component: kubernetes", new: "{component: extras", wantErr: []string{`"extras" is not one of the pointer's components`}},
		{name: "relative mirror list", old: "/etc/nvke/apt-mirrors.txt", new: "etc/apt-mirrors.txt", wantErr: []string{"is not an absolute path"}},
		{name: "bad base name", old: "name: nvke-node-base", new: "name: NVKE_Base", wantErr: []string{"spec.packages.base.name"}},
		{name: "empty base", old: "[ubuntu-server-minimal, nvke-agent]", new: "[]", wantErr: []string{"spec.packages.base.depends: must not be empty"}},
		{name: "bad relation", old: "[ubuntu-server-minimal, nvke-agent]", new: `["nvke-agent (~ 1)"]`, wantErr: []string{"is not a package name or a constrained one"}},
		{name: "depends listed twice", old: "[ubuntu-server-minimal, nvke-agent]", new: `[nvke-agent, "nvke-agent (>= 1.0)"]`, wantErr: []string{`"nvke-agent" is listed twice`}},
		{name: "conflict that is also a depend", old: "conflicts: [snapd]", new: "conflicts: [nvke-agent]", wantErr: []string{`"nvke-agent" is also a Depends`}},
		{name: "default among alternatives", old: "alternatives: [nvke-node-storage-lvm-luks]", new: "alternatives: [nvke-node-storage-lvm]", wantErr: []string{"is the default"}},
		{name: "bad group name", old: "    kata:", new: "    Kata_VM:", wantErr: []string{`"Kata_VM" is not a group name`}},
		{name: "group renders the pointer", old: "name: nvke-release", new: "name: nvke-node-kata", wantErr: []string{`group "kata" renders nvke-node-kata, which the spec already names`}},
		{name: "group renders the base", old: "    kata:", new: "    base:", wantErr: []string{`group "base" renders nvke-node-base, which the spec already names`}},
		{name: "group renders a component", old: "    kata:", new: "    storage:", wantErr: []string{`group "storage" renders nvke-node-storage`}},
		{name: "group renders a depend", old: "[cryptsetup]", new: "[nvke-node-kata]", wantErr: []string{`group "kata" renders nvke-node-kata`}},
		{name: "base conflicts with a group", old: "conflicts: [snapd]", new: "conflicts: [snapd, nvke-node-kata]", wantErr: []string{`group "kata" renders nvke-node-kata`}},
		{name: "empty group", old: `kata: ["erofs-utils (>= 1.8.2)"]`, new: "kata: []", wantErr: []string{"spec.metapackages.kata: must not be empty"}},
		{name: "bad patch glob", old: `["linux-*", rdma-core]`, new: `["linux-[*"]`, wantErr: []string{"is not a package glob"}},
		{name: "unknown foreign action", old: "foreignPackages: fail", new: "foreignPackages: ignore", wantErr: []string{`"ignore" is not one of [fail warn]`}},
		{name: "unknown verify component", old: "{kubernetes: installed-stream}", new: "{kubernetes: all-streams}", wantErr: []string{`"all-streams" is not one of`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := valid
			if tt.old != "" {
				require.Contains(t, valid, tt.old, "test edits text the valid spec does not have")
				input = strings.Replace(valid, tt.old, tt.new, 1)
			}
			r, err := Parse([]byte(input))
			if len(tt.wantErr) == 0 {
				require.NoError(t, err)
				assert.Equal(t, "noble", r.Metadata.Series)
				assert.Equal(t, "linux-nvidia-64k", r.Spec.Kernel["arm64"])
				return
			}
			require.ErrorIs(t, err, ErrInvalid)
			for _, want := range tt.wantErr {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestValidateReportsEveryProblem(t *testing.T) {
	r, err := Parse([]byte(valid))
	require.NoError(t, err)
	r.Spec.Architectures = nil
	r.Spec.Verify.ForeignPackages = ""
	r.Metadata.Name = ""

	err = r.Validate()
	require.ErrorIs(t, err, ErrInvalid)
	for _, want := range []string{
		"spec.architectures: must not be empty",
		"spec.verify.foreignPackages",
		"metadata.name",
	} {
		assert.Contains(t, err.Error(), want)
	}
}

var cniDeb = regexp.MustCompile(`^nvke-cni-([a-z]+)-(?:manifests|images)-([0-9]+\.[0-9]+\.[0-9]+)$`)

// TestCommittedSpecs keeps the specs in os-image/release valid and named after their series.
func TestCommittedSpecs(t *testing.T) {
	all, err := filepath.Glob(filepath.Join("..", "..", "release", "*.yaml"))
	require.NoError(t, err)
	// Locks sit beside the specs as <ver>.lock.yaml.
	paths := slices.DeleteFunc(all, func(p string) bool { return strings.HasSuffix(p, ".lock.yaml") })
	names := make([]string, len(paths))
	for i, p := range paths {
		names[i] = filepath.Base(p)
	}
	require.ElementsMatch(t, []string{"24.04.yaml", "26.04.yaml"}, names)

	for _, p := range paths {
		t.Run(filepath.Base(p), func(t *testing.T) {
			r, err := Load(p)
			require.NoError(t, err)
			assert.Equal(t, SeriesVersion[r.Metadata.Series]+".yaml", filepath.Base(p))
			for _, lock := range r.Spec.Inputs.Locks {
				_, err := os.Stat(filepath.Join("..", "..", "..", lock))
				assert.NoError(t, err, "lock %s", lock)
			}
			// A CNI deb the base names must be one its component lock builds, for every architecture.
			for _, d := range r.Spec.Packages.Base.Depends {
				m := cniDeb.FindStringSubmatch(relationName(d))
				if m == nil {
					continue
				}
				dir := "os-image/packages/cni-" + m[1] + "/lock"
				assert.Contains(t, r.Spec.Inputs.Locks, dir, "%s needs its component lock", d)
				for _, arch := range r.Spec.Architectures {
					lock := filepath.Join("..", "..", "..", dir, arch, "v"+m[2]+".lock")
					_, err := os.Stat(lock)
					assert.NoError(t, err, "%s has no %s lock", d, arch)
				}
			}
		})
	}
}
