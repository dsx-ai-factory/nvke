// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/dpkg"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
	"github.com/dsx-ai-factory/nvke/os-image/internal/verify"
)

// pkg is "name[:arch] version [status]" as a dpkg stanza.
func status(t *testing.T, lines ...string) dpkg.Manifest {
	t.Helper()
	var b strings.Builder
	for _, l := range lines {
		f := strings.Fields(l)
		name, arch := f[0], "amd64"
		if n, a, ok := strings.Cut(name, ":"); ok {
			name, arch = n, a
		}
		st := "install ok installed"
		if len(f) > 2 {
			st = strings.Join(f[2:], " ")
		}
		fmt.Fprintf(&b, "Package: %s\nStatus: %s\nArchitecture: %s\nVersion: %s\n\n", name, st, arch, f[1])
	}
	m, err := dpkg.Parse(strings.NewReader(b.String()))
	require.NoError(t, err)
	return m
}

func lp(name, arch, version string, opts ...func(*release.LockedPackage)) release.LockedPackage {
	p := release.LockedPackage{Name: name, Arch: arch, Version: version, Origin: "ubuntu"}
	for _, o := range opts {
		o(&p)
	}
	return p
}

func layouts(l ...string) func(*release.LockedPackage) {
	return func(p *release.LockedPackage) { p.Layouts = l }
}

func stream(s string) func(*release.LockedPackage) {
	return func(p *release.LockedPackage) {
		p.Component, p.Stream, p.Origin = "kubernetes", s, "lock/kubeadm-distro"
	}
}

func lock(pkgs ...release.LockedPackage) *release.Lock {
	return &release.Lock{
		Metadata: release.LockMetadata{Name: "nvke-node", Series: "resolute"},
		Inputs:   release.LockInputs{Ubuntu: release.LockedSnapshot{Snapshot: "20261119T000000Z"}},
		Packages: map[string][]release.LockedPackage{"amd64": pkgs},
	}
}

type want struct {
	kind     verify.Kind
	severity verify.Severity
	pkg      string
}

func TestCompare(t *testing.T) {
	k136 := []release.LockedPackage{
		lp("nvke-kubeadm-distro-1.36.3", "amd64", "2", stream("kubernetes/1.36.3")),
		lp("nvke-cni-calico-images-3.30.1", "amd64", "1", stream("calico/3.30.1")),
	}
	k137 := lp("nvke-kubeadm-distro-1.37.2", "amd64", "2", stream("kubernetes/1.37.2"))
	failForeign := &release.Verify{ForeignPackages: "fail"}

	tests := []struct {
		name    string
		lock    *release.Lock
		status  []string
		opts    verify.Options
		want    []want
		streams []string
	}{
		{
			name:   "an image that matches the lock has no findings",
			lock:   lock(lp("bash", "amd64", "5.2"), lp("tzdata", "all", "2026a")),
			status: []string{"bash 5.2", "tzdata:all 2026a"},
		},
		{
			name:   "a locked package the image lacks is missing",
			lock:   lock(lp("bash", "amd64", "5.2"), lp("socat", "amd64", "1.8")),
			status: []string{"bash 5.2"},
			want:   []want{{verify.KindMissing, verify.SeverityFail, "socat"}},
		},
		{
			name:   "a different version is drift",
			lock:   lock(lp("bash", "amd64", "5.2")),
			status: []string{"bash 5.3"},
			want:   []want{{verify.KindDrift, verify.SeverityFail, "bash"}},
		},
		{
			name:   "an unversioned entry, built from the commit, has nothing to drift from",
			lock:   lock(lp("nvke-agent", "amd64", "", func(p *release.LockedPackage) { p.Origin = "local/nvke" })),
			status: []string{"nvke-agent 0.25.0-12-gabc"},
		},
		{
			name:   "a package the lock does not hold is foreign, rated by the policy",
			lock:   lock(lp("bash", "amd64", "5.2")),
			status: []string{"bash 5.2", "snapd 2.68"},
			opts:   verify.Options{Policy: failForeign},
			want:   []want{{verify.KindForeign, verify.SeverityFail, "snapd"}},
		},
		{
			name:   "foreign under warn is a warning",
			lock:   lock(lp("bash", "amd64", "5.2")),
			status: []string{"bash 5.2", "snapd 2.68"},
			opts:   verify.Options{Policy: &release.Verify{ForeignPackages: "warn"}},
			want:   []want{{verify.KindForeign, verify.SeverityWarn, "snapd"}},
		},
		{
			name:   "an allow-listed foreign package is reported as info, by glob",
			lock:   lock(lp("bash", "amd64", "5.2")),
			status: []string{"bash 5.2", "linux-image-6.8.0-1 6.8.0", "snapd 2.68"},
			opts:   verify.Options{Policy: &release.Verify{ForeignPackages: "fail", AllowForeign: []string{"linux-image-*"}}},
			want: []want{
				{verify.KindForeign, verify.SeverityInfo, "linux-image-6.8.0-1"},
				{verify.KindForeign, verify.SeverityFail, "snapd"},
			},
		},
		{
			// The lock is apt's answer, so a dependency alternative is already
			// the one apt chose. The POC followed only the first alternative.
			name:   "the second alternative, when it is the one apt locked, is not drift",
			lock:   lock(lp("dracut", "amd64", "108")),
			status: []string{"dracut 108"},
		},
		{
			name:   "the unchosen first alternative is foreign and the chosen one missing",
			lock:   lock(lp("dracut", "amd64", "108")),
			status: []string{"initramfs-tools 0.142"},
			opts:   verify.Options{Policy: failForeign},
			want: []want{
				{verify.KindMissing, verify.SeverityFail, "dracut"},
				{verify.KindForeign, verify.SeverityFail, "initramfs-tools"},
			},
		},
		{
			// The POC skipped virtual names. The lock holds the real
			// provider; a virtual name is never installed, so it is neither
			// missing nor foreign.
			name:   "a virtual name satisfied by a locked provider raises nothing",
			lock:   lock(lp("postfix", "amd64", "3.9"), lp("bash", "amd64", "5.2")),
			status: []string{"postfix 3.9", "bash 5.2"},
		},
		{
			name:   "a package that only Provides a locked name is not that package",
			lock:   lock(lp("rdma-core", "amd64", "61.0")),
			status: []string{"doca-rdma 2607"},
			opts:   verify.Options{Policy: failForeign},
			want: []want{
				{verify.KindMissing, verify.SeverityFail, "rdma-core"},
				{verify.KindForeign, verify.SeverityFail, "doca-rdma"},
			},
		},
		{
			name:   "a package locked only for another layout is reported, not silently known",
			lock:   lock(lp("bash", "amd64", "5.2"), lp("clevis", "amd64", "20", layouts("lvm-luks"))),
			status: []string{"bash 5.2", "clevis 20"},
			opts:   verify.Options{Layout: "lvm"},
			want:   []want{{verify.KindOtherLayout, verify.SeverityWarn, "clevis"}},
		},
		{
			name:   "a package locked for another layout that is absent raises nothing",
			lock:   lock(lp("bash", "amd64", "5.2"), lp("clevis", "amd64", "20", layouts("lvm-luks"))),
			status: []string{"bash 5.2"},
			opts:   verify.Options{Layout: "lvm"},
		},
		{
			name:   "a package locked for this layout is not other-layout",
			lock:   lock(lp("clevis", "amd64", "20", layouts("lvm-luks"))),
			status: []string{"clevis 20"},
			opts:   verify.Options{Layout: "lvm-luks"},
		},
		{
			name:   "a held package at the locked version is reported, not failed",
			lock:   lock(lp("kubelet", "amd64", "1.34.2-1.1")),
			status: []string{"kubelet 1.34.2-1.1 hold ok installed"},
			want:   []want{{verify.KindHeld, verify.SeverityWarn, "kubelet"}},
		},
		{
			name:   "a held package at another version is drift and held",
			lock:   lock(lp("kubelet", "amd64", "1.34.2-1.1")),
			status: []string{"kubelet 1.33.0-1.1 hold ok installed"},
			want: []want{
				{verify.KindDrift, verify.SeverityFail, "kubelet"},
				{verify.KindHeld, verify.SeverityWarn, "kubelet"},
			},
		},
		{
			name:   "a half-configured package is present but incomplete",
			lock:   lock(lp("nvke-agent", "amd64", "0.25.0")),
			status: []string{"nvke-agent 0.25.0 install ok half-configured"},
			want:   []want{{verify.KindIncomplete, verify.SeverityFail, "nvke-agent"}},
		},
		{
			name:   "an unpacked package is present but incomplete",
			lock:   lock(lp("socat", "amd64", "1.8")),
			status: []string{"socat 1.8 install ok unpacked"},
			want:   []want{{verify.KindIncomplete, verify.SeverityFail, "socat"}},
		},
		{
			name:   "config-files left behind do not count as installed",
			lock:   lock(lp("socat", "amd64", "1.8")),
			status: []string{"socat 1.8 deinstall ok config-files"},
			want:   []want{{verify.KindMissing, verify.SeverityFail, "socat"}},
		},
		{
			name:   "a half-configured foreign package is foreign, with its state",
			lock:   lock(lp("bash", "amd64", "5.2")),
			status: []string{"bash 5.2", "snapd 2.68 install ok half-configured"},
			opts:   verify.Options{Policy: failForeign},
			want:   []want{{verify.KindForeign, verify.SeverityFail, "snapd"}},
		},
		{
			name:   "the same name for two architectures is two packages",
			lock:   lock(lp("libc6", "amd64", "2.41")),
			status: []string{"libc6 2.41", "libc6:arm64 2.41"},
			opts:   verify.Options{Policy: failForeign},
			want:   []want{{verify.KindForeign, verify.SeverityFail, "libc6"}},
		},
		{
			name:   "a layout-only package is not expected on another layout and is not foreign there, but is reported",
			lock:   lock(lp("lvm2", "amd64", "2.03"), lp("clevis", "amd64", "20", layouts("lvm-luks"))),
			status: []string{"lvm2 2.03", "clevis 20"},
			opts:   verify.Options{Layout: "lvm", Policy: failForeign},
			want:   []want{{verify.KindOtherLayout, verify.SeverityWarn, "clevis"}},
		},
		{
			name:   "a layout-only package is missing on its own layout",
			lock:   lock(lp("lvm2", "amd64", "2.03"), lp("clevis", "amd64", "20", layouts("lvm-luks"))),
			status: []string{"lvm2 2.03"},
			opts:   verify.Options{Layout: "lvm-luks"},
			want:   []want{{verify.KindMissing, verify.SeverityFail, "clevis"}},
		},
		{
			name:   "no layout expects every layout's packages",
			lock:   lock(lp("clevis", "amd64", "20", layouts("lvm-luks"))),
			status: []string{"bash 5.2"},
			opts:   verify.Options{Policy: &release.Verify{ForeignPackages: "warn"}},
			want: []want{
				{verify.KindMissing, verify.SeverityFail, "clevis"},
				{verify.KindForeign, verify.SeverityWarn, "bash"},
			},
		},
		{
			name:    "only the installed Kubernetes stream is expected",
			lock:    lock(append([]release.LockedPackage{k137}, k136...)...),
			status:  []string{"nvke-kubeadm-distro-1.37.2 2"},
			opts:    verify.Options{Policy: &release.Verify{ForeignPackages: "fail", Components: map[string]string{"kubernetes": "installed-stream"}}},
			streams: []string{"kubernetes/1.37.2"},
		},
		{
			name: "a missing package in the installed stream is reported",
			lock: lock(k137, lp("nvke-cni-calico-images-3.30.1", "amd64", "1", stream("kubernetes/1.37.2")),
				lp("nvke-kubeadm-distro-1.36.3", "amd64", "2", stream("kubernetes/1.36.3"))),
			status:  []string{"nvke-kubeadm-distro-1.37.2 2"},
			opts:    verify.Options{Policy: &release.Verify{ForeignPackages: "fail", Components: map[string]string{"kubernetes": "installed-stream"}}},
			want:    []want{{verify.KindMissing, verify.SeverityFail, "nvke-cni-calico-images-3.30.1"}},
			streams: []string{"kubernetes/1.37.2"},
		},
		{
			name:    "a stream with no installed package is not expected",
			lock:    lock(append([]release.LockedPackage{k137}, k136...)...),
			status:  []string{"nvke-kubeadm-distro-1.36.3 2", "nvke-kubeadm-distro-1.37.2 2"},
			opts:    verify.Options{Policy: &release.Verify{ForeignPackages: "fail", Components: map[string]string{"kubernetes": "installed-stream"}}},
			streams: []string{"kubernetes/1.36.3", "kubernetes/1.37.2"},
		},
		{
			name:   "without the stream policy every locked stream is expected",
			lock:   lock(append([]release.LockedPackage{k137}, k136...)...),
			status: []string{"nvke-kubeadm-distro-1.37.2 2"},
			opts:   verify.Options{Policy: &release.Verify{ForeignPackages: "fail"}},
			want: []want{
				{verify.KindMissing, verify.SeverityFail, "nvke-cni-calico-images-3.30.1"},
				{verify.KindMissing, verify.SeverityFail, "nvke-kubeadm-distro-1.36.3"},
			},
		},
		{
			name:    "an unlocked stream package is foreign",
			lock:    lock(k137),
			status:  []string{"nvke-kubeadm-distro-1.37.2 2", "nvke-kubeadm-distro-1.35.3 2"},
			opts:    verify.Options{Policy: &release.Verify{ForeignPackages: "fail", Components: map[string]string{"kubernetes": "installed-stream"}}},
			want:    []want{{verify.KindForeign, verify.SeverityFail, "nvke-kubeadm-distro-1.35.3"}},
			streams: []string{"kubernetes/1.37.2"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			opts.Arch = "amd64"
			report, err := verify.Compare(tc.lock, status(t, tc.status...), opts)
			require.NoError(t, err)

			var got []want
			for _, f := range report.Findings {
				got = append(got, want{f.Kind, f.Severity, f.Package})
			}
			require.ElementsMatch(t, tc.want, got)
			if tc.streams != nil {
				require.Equal(t, tc.streams, report.Streams)
			}
			require.Equal(t, verify.ReportSchema, report.SchemaVersion)
		})
	}
}

func TestCompareSummary(t *testing.T) {
	l := lock(lp("bash", "amd64", "5.2"), lp("socat", "amd64", "1.8"), lp("tzdata", "all", "2026a"))
	m := status(t, "bash 5.3", "tzdata:all 2026a", "snapd 2.68", "vim 9.1")
	r, err := verify.Compare(l, m, verify.Options{Arch: "amd64", Policy: &release.Verify{ForeignPackages: "fail", AllowForeign: []string{"vim"}}})
	require.NoError(t, err)
	require.Equal(t, verify.Summary{Missing: 1, Drift: 1, Foreign: 1, AllowedForeign: 1, Expected: 3, Installed: 4}, r.Summary)
	require.Equal(t, 3, r.Failing(), "missing, drift and the foreign package fail; the allowed one does not")
	require.Equal(t, "20261119T000000Z", r.Snapshot)
}

func TestCompareDefaultsToTheShippedPolicy(t *testing.T) {
	r, err := verify.Compare(lock(lp("bash", "amd64", "5.2")), status(t, "bash 5.2", "snapd 2.68"), verify.Options{Arch: "amd64"})
	require.NoError(t, err)
	require.Len(t, r.Findings, 1)
	require.Equal(t, verify.SeverityFail, r.Findings[0].Severity)
}

func TestCompareErrors(t *testing.T) {
	_, err := verify.Compare(lock(lp("bash", "amd64", "5.2")), status(t, "bash 5.2"), verify.Options{Arch: "arm64"})
	require.ErrorIs(t, err, verify.ErrNoArch)
}

// A half-installed package can lack an Architecture field. It is still the
// locked package, in the wrong state: incomplete, not missing.
func TestCompareFindsAPackageWithNoArchitectureByName(t *testing.T) {
	m, err := dpkg.Parse(strings.NewReader("Package: nvke-agent\nStatus: install ok half-installed\nVersion: 0.25.0\n\n"))
	require.NoError(t, err)

	r, err := verify.Compare(lock(lp("nvke-agent", "amd64", "0.25.0")), m, verify.Options{Arch: "amd64"})

	require.NoError(t, err)
	require.Len(t, r.Findings, 1)
	require.Equal(t, verify.KindIncomplete, r.Findings[0].Kind)
	require.Equal(t, "nvke-agent", r.Findings[0].Package)
	require.Equal(t, 0, r.Summary.Missing)
}

func noArchManifest(t *testing.T, stanzas ...string) dpkg.Manifest {
	t.Helper()
	m, err := dpkg.Parse(strings.NewReader(strings.Join(stanzas, "\n\n") + "\n\n"))
	require.NoError(t, err)
	return m
}

func TestCompareReportsAnUnlockedPackageWithNoArchitecture(t *testing.T) {
	m := noArchManifest(t,
		"Package: bash\nStatus: install ok installed\nArchitecture: amd64\nVersion: 5.2",
		"Package: evil-tool\nStatus: install ok half-installed\nVersion: 1.0",
	)

	r, err := verify.Compare(lock(lp("bash", "amd64", "5.2")), m, verify.Options{Arch: "amd64"})

	require.NoError(t, err)
	require.Len(t, r.Findings, 1)
	require.Equal(t, verify.KindForeign, r.Findings[0].Kind)
	require.Equal(t, "evil-tool", r.Findings[0].Package)
	require.Empty(t, r.Findings[0].Arch)
	require.Equal(t, 2, r.Summary.Installed, "the record with no architecture is installed state too")
}

func TestCompareJudgesAPackageWithNoArchitectureByNameAlone(t *testing.T) {
	l := lock(lp("bash", "amd64", "5.2"), lp("clevis", "amd64", "20", layouts("lvm-luks")))
	m := noArchManifest(t,
		"Package: bash\nStatus: install ok half-installed\nVersion: 5.2",
		"Package: clevis\nStatus: install ok half-installed\nVersion: 20",
	)

	r, err := verify.Compare(l, m, verify.Options{Arch: "amd64", Layout: "lvm"})

	require.NoError(t, err)
	require.Len(t, r.Findings, 2)
	require.Equal(t, verify.KindIncomplete, r.Findings[0].Kind, "bash is locked, so it is incomplete rather than foreign")
	require.Equal(t, "bash", r.Findings[0].Package)
	require.Equal(t, verify.KindOtherLayout, r.Findings[1].Kind)
	require.Equal(t, "clevis", r.Findings[1].Package)
}

func TestCompareClaimsAPackageWithNoArchitectureOnce(t *testing.T) {
	m := noArchManifest(t, "Package: tzdata\nStatus: install ok half-installed\nVersion: 2026a")

	r, err := verify.Compare(lock(lp("tzdata", "amd64", "2026a"), lp("tzdata", "all", "2026a")), m, verify.Options{Arch: "amd64"})

	require.NoError(t, err)
	var kinds []verify.Kind
	for _, f := range r.Findings {
		kinds = append(kinds, f.Kind)
	}
	require.ElementsMatch(t, []verify.Kind{verify.KindIncomplete, verify.KindMissing}, kinds, "one record answers one lock entry")
}
