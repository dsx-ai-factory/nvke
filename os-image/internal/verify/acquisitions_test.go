// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package verify_test

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
	"github.com/dsx-ai-factory/nvke/os-image/internal/verify"
)

// deb is a captured archive: its bytes stand in for the .deb.
type deb struct {
	name, version, arch, content string
}

func sum(content string) string {
	s := sha256.Sum256([]byte(content))
	return hex.EncodeToString(s[:])
}

func archive(d deb) verify.CapturedArchive {
	return verify.CapturedArchive{
		Name: d.name, Version: d.version, Architecture: d.arch,
		Digest: "sha256:" + sum(d.content), Size: int64(len(d.content)), Path: "packages/" + sum(d.content) + ".deb",
		RepositoryURIs: []string{"https://snapshot.ubuntu.com/ubuntu/20261119T000000Z/pool/main/" + d.name + ".deb"},
	}
}

// captureTar writes the tar the recorder exports. edit may change the manifest
// before it is written; members are the archives' own bytes.
func captureTar(t *testing.T, debs []deb, edit func(*verify.Capture), members map[string]string) []byte {
	t.Helper()
	c := verify.Capture{SchemaVersion: verify.CaptureSchema, Architecture: "amd64", Scope: "apt-pre-install-pkgs"}
	for _, d := range debs {
		c.Packages = append(c.Packages, archive(d))
	}
	if edit != nil {
		edit(&c)
	}
	raw, err := json.Marshal(c)
	require.NoError(t, err)
	if members == nil {
		members = map[string]string{}
		for _, d := range debs {
			members["packages/"+sum(d.content)+".deb"] = d.content
		}
	}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	write := func(name, content string) {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o444, Size: int64(len(content)), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(content))
		require.NoError(t, err)
	}
	write("manifest.json", string(raw))
	for _, d := range debs {
		name := "packages/" + sum(d.content) + ".deb"
		if content, ok := members[name]; ok {
			write(name, content)
			delete(members, name)
		}
	}
	for name, content := range members {
		write(name, content)
	}
	require.NoError(t, tw.Close())
	return buf.Bytes()
}

func TestReadCapture(t *testing.T) {
	bash := deb{"bash", "5.2", "amd64", "bash bytes"}
	tz := deb{"tzdata", "2026a", "all", "tzdata bytes"}

	c, err := verify.ReadCapture(bytes.NewReader(captureTar(t, []deb{bash, tz}, nil, nil)))
	require.NoError(t, err)
	require.Equal(t, "amd64", c.Architecture)
	require.Equal(t, "apt-pre-install-pkgs", c.Scope)
	require.Len(t, c.Packages, 2)
	require.Equal(t, sum("bash bytes"), c.Packages[0].SHA256())
}

func TestReadCaptureErrors(t *testing.T) {
	bash := deb{"bash", "5.2", "amd64", "bash bytes"}
	bashMember := "packages/" + sum("bash bytes") + ".deb"

	tests := []struct {
		name    string
		tar     func(t *testing.T) []byte
		wantErr string
	}{
		{"not a tar", func(*testing.T) []byte { return []byte("{}") }, "reading the first member"},
		{"manifest not first", func(t *testing.T) []byte {
			var buf bytes.Buffer
			tw := tar.NewWriter(&buf)
			require.NoError(t, tw.WriteHeader(&tar.Header{Name: bashMember, Mode: 0o444, Typeflag: tar.TypeReg}))
			require.NoError(t, tw.Close())
			return buf.Bytes()
		}, "not manifest.json"},
		{"another schema", func(t *testing.T) []byte {
			return captureTar(t, []deb{bash}, func(c *verify.Capture) { c.SchemaVersion = "nkd.dev/package-acquisitions/v2" }, nil)
		}, "schemaVersion"},
		{"no packages", func(t *testing.T) []byte { return captureTar(t, nil, nil, nil) }, "needs an architecture and packages"},
		{"a digest that is not sha256", func(t *testing.T) []byte {
			return captureTar(t, []deb{bash}, func(c *verify.Capture) { c.Packages[0].Digest = "md5:abc" }, nil)
		}, "is not sha256:<64 hex>"},
		{"a path not named by the digest", func(t *testing.T) []byte {
			return captureTar(t, []deb{bash}, func(c *verify.Capture) { c.Packages[0].Path = "packages/bash.deb" }, nil)
		}, "is not packages/<sha256>.deb"},
		{"a member whose bytes are not the manifest's", func(t *testing.T) []byte {
			return captureTar(t, []deb{bash}, nil, map[string]string{bashMember: "other bytes"})
		}, "is not the size and sha256 the manifest records"},
		{"a package with no member", func(t *testing.T) []byte {
			return captureTar(t, []deb{bash}, nil, map[string]string{})
		}, "has no member"},
		{"a member the manifest does not name", func(t *testing.T) []byte {
			return captureTar(t, []deb{bash}, nil, map[string]string{bashMember: "bash bytes", "packages/extra.deb": "x"})
		}, "is not in the manifest"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := verify.ReadCapture(bytes.NewReader(tc.tar(t)))
			require.ErrorIs(t, err, verify.ErrInvalidCapture)
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func pinned(content string) func(*release.LockedPackage) {
	return func(p *release.LockedPackage) { p.SHA256, p.Size = sum(content), int64(len(content)) }
}

func TestCompareAcquisitions(t *testing.T) {
	failForeign := &release.Verify{ForeignPackages: "fail", AllowForeign: []string{"vim"}}
	tests := []struct {
		name    string
		lock    *release.Lock
		debs    []deb
		opts    verify.Options
		want    []want
		matched int
	}{
		{
			name:    "archives that are the locked bytes are clean, origin included",
			lock:    lock(lp("bash", "amd64", "5.2", pinned("bash")), lp("tzdata", "all", "2026a", pinned("tz"))),
			debs:    []deb{{"bash", "5.2", "amd64", "bash"}, {"tzdata", "2026a", "all", "tz"}},
			matched: 2,
		},
		{
			name: "an archive with other bytes at the locked version is unlocked-bytes",
			lock: lock(lp("bash", "amd64", "5.2", pinned("bash"))),
			debs: []deb{{"bash", "5.2", "amd64", "rebuilt bash"}},
			want: []want{{verify.KindUnlockedBytes, verify.SeverityFail, "bash"}},
		},
		{
			name: "an archive at another version is unlocked-bytes",
			lock: lock(lp("bash", "amd64", "5.2", pinned("bash"))),
			debs: []deb{{"bash", "5.3", "amd64", "bash"}},
			want: []want{{verify.KindUnlockedBytes, verify.SeverityFail, "bash"}},
		},
		{
			name:    "a second archive of a locked package at another version is unlocked-bytes",
			lock:    lock(lp("bash", "amd64", "5.2", pinned("bash"))),
			debs:    []deb{{"bash", "5.2", "amd64", "bash"}, {"bash", "5.3", "amd64", "newer bash"}},
			want:    []want{{verify.KindUnlockedBytes, verify.SeverityFail, "bash"}},
			matched: 1,
		},
		{
			name: "an archive of a package the lock does not hold is rated like a foreign one",
			lock: lock(lp("bash", "amd64", "5.2", pinned("bash"))),
			debs: []deb{{"bash", "5.2", "amd64", "bash"}, {"snapd", "2.68", "amd64", "snapd"}, {"vim", "9.1", "amd64", "vim"}},
			opts: verify.Options{Policy: failForeign},
			want: []want{
				{verify.KindUnlockedArchive, verify.SeverityFail, "snapd"},
				{verify.KindUnlockedArchive, verify.SeverityInfo, "vim"},
			},
			matched: 1,
		},
		{
			name: "an unlocked archive under warn is a warning",
			lock: lock(lp("bash", "amd64", "5.2", pinned("bash"))),
			debs: []deb{{"snapd", "2.68", "amd64", "snapd"}},
			opts: verify.Options{Policy: &release.Verify{ForeignPackages: "warn"}},
			want: []want{{verify.KindUnlockedArchive, verify.SeverityWarn, "snapd"}},
		},
		{
			name: "an archive of an entry that pins no sha256 cannot be checked",
			lock: lock(lp("nvke-agent", "amd64", "", func(p *release.LockedPackage) { p.Origin = "local/nvke" })),
			debs: []deb{{"nvke-agent", "0.25.0", "amd64", "agent"}},
			want: []want{{verify.KindUnpinnedBytes, verify.SeverityWarn, "nvke-agent"}},
		},
		{
			name: "an entry that pins a version and no sha256 still checks the version",
			lock: lock(lp("kubeadm", "amd64", "1.36.3", func(p *release.LockedPackage) { p.Origin = "lock/kubeadm" })),
			debs: []deb{{"kubeadm", "1.36.2", "amd64", "kubeadm"}},
			want: []want{{verify.KindUnlockedBytes, verify.SeverityFail, "kubeadm"}},
		},
		{
			name:    "a package locked only for another layout is matched by its bytes",
			lock:    lock(lp("clevis", "amd64", "20", layouts("lvm-luks"), pinned("clevis"))),
			debs:    []deb{{"clevis", "20", "amd64", "clevis"}},
			opts:    verify.Options{Layout: "lvm"},
			matched: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := verify.ReadCapture(bytes.NewReader(captureTar(t, tc.debs, nil, nil)))
			require.NoError(t, err)
			opts := tc.opts
			opts.Arch, opts.Acquisitions = "amd64", c
			// The manifest comparison is TestCompare's; only the acquisition kinds are asserted.
			report, err := verify.Compare(tc.lock, status(t, "dpkg 1.22"), opts)
			require.NoError(t, err)

			var got []want
			for _, f := range report.Findings {
				switch f.Kind {
				case verify.KindUnlockedBytes, verify.KindUnlockedArchive, verify.KindUnpinnedBytes:
					got = append(got, want{f.Kind, f.Severity, f.Package})
				}
			}
			require.ElementsMatch(t, tc.want, got)
			require.Equal(t, &verify.AcquisitionCheck{Scope: "apt-pre-install-pkgs", Archives: len(tc.debs), Matched: tc.matched}, report.Acquisitions)
		})
	}
}

func TestCompareAcquisitionsFindingCarriesTheLock(t *testing.T) {
	l := lock(lp("bash", "amd64", "5.2", pinned("bash")), lp("snapd", "amd64", "2.68", pinned("snapd")))
	c, err := verify.ReadCapture(bytes.NewReader(captureTar(t, []deb{{"bash", "5.2", "amd64", "rebuilt bash"}, {"vim", "9.1", "amd64", "vim"}}, nil, nil)))
	require.NoError(t, err)

	r, err := verify.Compare(l, status(t, "bash 5.2", "snapd 2.68"), verify.Options{Arch: "amd64", Acquisitions: c})

	require.NoError(t, err)
	require.Equal(t, []verify.Finding{
		{
			Kind: verify.KindUnlockedBytes, Severity: verify.SeverityFail, Package: "bash", Arch: "amd64", Locked: "5.2", Origin: "ubuntu",
			Acquired: "5.2", AcquiredSHA256: sum("rebuilt bash"), LockedSHA256: sum("bash"),
		},
		{Kind: verify.KindUnlockedArchive, Severity: verify.SeverityFail, Package: "vim", Arch: "amd64", Acquired: "9.1", AcquiredSHA256: sum("vim")},
	}, r.Findings)
	require.Equal(t, verify.Summary{UnlockedBytes: 1, UnlockedArchive: 1, Expected: 2, Installed: 2}, r.Summary)
	require.Equal(t, 2, r.Failing())
}

func TestCompareWithoutAcquisitionsChecksNoOrigin(t *testing.T) {
	r, err := verify.Compare(lock(lp("bash", "amd64", "5.2")), status(t, "bash 5.2"), verify.Options{Arch: "amd64"})
	require.NoError(t, err)
	require.Nil(t, r.Acquisitions, "a report without a capture must not read as clean, origin included")

	raw, err := json.Marshal(r)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "acquisitions")
	require.NotContains(t, string(raw), "unlocked", "the v1 report without a capture is unchanged")
}

func TestCompareAcquisitionsErrors(t *testing.T) {
	c, err := verify.ReadCapture(bytes.NewReader(captureTar(t, []deb{{"bash", "5.2", "arm64", "bash"}}, func(c *verify.Capture) { c.Architecture = "arm64" }, nil)))
	require.NoError(t, err)

	_, err = verify.Compare(lock(lp("bash", "amd64", "5.2")), status(t, "bash 5.2"), verify.Options{Arch: "amd64", Acquisitions: c})

	require.ErrorIs(t, err, verify.ErrCaptureArch)
}
