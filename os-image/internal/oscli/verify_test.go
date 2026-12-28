// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package oscli_test

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/oscli"
	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
	"github.com/dsx-ai-factory/nvke/os-image/internal/verify"
)

// verifyLock is the smallest lock the reader accepts: verify reads, it does
// not validate, so it holds no digests.
const verifyLock = `apiVersion: nvke.dev/v1
kind: Lock
metadata: {name: nvke-node, series: resolute}
inputs:
  ubuntu: {archive: "https://snapshot.ubuntu.com/ubuntu", snapshot: "20261119T000000Z"}
packages:
  amd64:
    - {name: bash, arch: amd64, version: "5.2", origin: ubuntu}
    - {name: socat, arch: amd64, version: "1.8", origin: ubuntu}
`

const verifyStatus = `Package: dpkg
Status: install ok installed
Architecture: amd64
Version: 1.22.21

Package: bash
Status: install ok installed
Architecture: amd64
Version: 5.3

Package: snapd
Status: install ok installed
Architecture: amd64
Version: 2.68
`

func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func runVerify(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	app := oscli.NewApp("nvke-os", "test", "v1.2.3", oscli.VerifyCommand())
	var stdout, stderr bytes.Buffer
	code := oscli.Run(context.Background(), app, append([]string{"nvke-os", "verify"}, args...), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestVerifyCommandObservesWithoutFailing(t *testing.T) {
	root := writeRoot(t, verifyStatus)
	lock := writeFile(t, "lock.yaml", verifyLock)

	code, stdout, stderr := runVerify(t, "--root", root, "--lock", lock)

	require.Equal(t, 0, code, "observe mode exits success whatever it finds; stderr=%q", stderr)
	require.Empty(t, stderr)
	require.Contains(t, stdout, "arch amd64, observe mode", "the architecture comes from the root's dpkg package")
	require.Contains(t, stdout, "fail missing    socat:amd64 1.8 locked")
	require.Contains(t, stdout, "5.3 installed, 5.2 locked")
	require.Contains(t, stdout, "fail foreign    snapd:amd64 2.68 installed")
	require.Contains(t, stdout, "4 would fail")
}

func TestVerifyCommandAppliesTheSpecPolicy(t *testing.T) {
	root := writeRoot(t, verifyStatus)
	lock := writeFile(t, "lock.yaml", verifyLock)
	spec := filepath.Join("..", "..", "release", "26.04.yaml")

	code, stdout, stderr := runVerify(t, "--root", root, "--lock", lock, "--spec", spec, "--layout", "lvm")

	require.Equal(t, 0, code, stderr)
	require.Contains(t, stdout, "layout lvm")
	require.Contains(t, stdout, "foreign")
}

func TestVerifyCommandWarnsWhenTheLockIsNotFromTheSpec(t *testing.T) {
	root := writeRoot(t, verifyStatus)
	lock := writeFile(t, "lock.yaml", verifyLock)
	spec := filepath.Join("..", "..", "release", "26.04.yaml")

	code, stdout, stderr := runVerify(t, "--root", root, "--lock", lock, "--spec", spec)
	require.Equal(t, 0, code, stderr)
	require.Contains(t, stdout, "warn the lock was resolved from spec")

	code, stdout, stderr = runVerify(t, "--root", root, "--lock", lock)
	require.Equal(t, 0, code, stderr)
	require.NotContains(t, stdout, "resolved from spec", "without a spec there is nothing to compare the lock with")
}

func TestVerifyCommandJSON(t *testing.T) {
	root := writeRoot(t, verifyStatus)
	lock := writeFile(t, "lock.yaml", verifyLock)

	code, stdout, stderr := runVerify(t, "--root", root, "--lock", lock, "--format", "json")

	require.Equal(t, 0, code, stderr)
	var report verify.Report
	dec := json.NewDecoder(bytes.NewBufferString(stdout))
	dec.DisallowUnknownFields()
	require.NoError(t, dec.Decode(&report))
	require.False(t, dec.More(), "stdout must hold exactly one JSON object")
	require.Equal(t, verify.ReportSchema, report.SchemaVersion)
	require.Equal(t, "amd64", report.Arch)
	require.Equal(t, 1, report.Summary.Missing)
	require.Equal(t, 1, report.Summary.Drift)
	require.Equal(t, 2, report.Summary.Foreign, "dpkg is not in this fixture lock")
}

// writeCapture writes the apt acquisition capture tar the recorder exports,
// with one archive per "name version content".
func writeCapture(t *testing.T, arch string, debs ...[3]string) string {
	t.Helper()
	type archive struct {
		Name           string   `json:"name"`
		Version        string   `json:"version"`
		Architecture   string   `json:"architecture"`
		Digest         string   `json:"digest"`
		Size           int      `json:"size"`
		Path           string   `json:"path"`
		RepositoryURIs []string `json:"repositoryUris"`
	}
	var pkgs []archive
	for _, d := range debs {
		s := sha256.Sum256([]byte(d[2]))
		sum := hex.EncodeToString(s[:])
		pkgs = append(pkgs, archive{d[0], d[1], arch, "sha256:" + sum, len(d[2]), "packages/" + sum + ".deb", []string{"https://example.invalid/" + d[0]}})
	}
	raw, err := json.Marshal(map[string]any{"schemaVersion": verify.CaptureSchema, "architecture": arch, "scope": "apt-pre-install-pkgs", "packages": pkgs})
	require.NoError(t, err)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	members := [][2]string{{"manifest.json", string(raw)}}
	for i, p := range pkgs {
		members = append(members, [2]string{p.Path, debs[i][2]})
	}
	for _, m := range members {
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: m[0], Mode: 0o444, Size: int64(len(m[1])), Typeflag: tar.TypeReg}))
		_, err := tw.Write([]byte(m[1]))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return writeFile(t, "apt-acquisitions.tar", buf.String())
}

func TestVerifyCommandChecksOriginByBytes(t *testing.T) {
	bash := sha256.Sum256([]byte("bash"))
	lockYAML := strings.Replace(verifyLock,
		`{name: bash, arch: amd64, version: "5.2", origin: ubuntu}`,
		`{name: bash, arch: amd64, version: "5.2", origin: ubuntu, size: 4, sha256: "`+hex.EncodeToString(bash[:])+`"}`, 1)
	lock := writeFile(t, "lock.yaml", lockYAML)
	root := writeRoot(t, verifyStatus)
	capture := writeCapture(t, "amd64", [3]string{"bash", "5.2", "bash"}, [3]string{"socat", "1.8", "socat"}, [3]string{"snapd", "2.68", "snapd"})

	code, stdout, stderr := runVerify(t, "--root", root, "--lock", lock, "--acquisitions", capture)
	require.Equal(t, 0, code, "observe mode exits success whatever it finds; stderr=%q", stderr)
	require.Contains(t, stdout, "origin from 3 captured archives, observe mode")
	require.Contains(t, stdout, "warn unpinned-bytes socat:amd64 1.8 acquired, 1.8 locked, origin ubuntu")
	require.Contains(t, stdout, "fail unlocked-archive snapd:amd64 2.68 acquired")
	require.Contains(t, stdout, "0 unlocked-bytes, 1 unlocked-archive (0 allowed), 1 unpinned-bytes; 1 of 3 captured archives locked; 5 would fail")

	code, stdout, stderr = runVerify(t, "--root", root, "--lock", lock, "--acquisitions", capture, "--format", "json")
	require.Equal(t, 0, code, stderr)
	var report verify.Report
	dec := json.NewDecoder(bytes.NewBufferString(stdout))
	dec.DisallowUnknownFields()
	require.NoError(t, dec.Decode(&report))
	require.Equal(t, &verify.AcquisitionCheck{Scope: "apt-pre-install-pkgs", Archives: 3, Matched: 1}, report.Acquisitions)
	require.Equal(t, 1, report.Summary.UnlockedArchive)
	require.Equal(t, 1, report.Summary.UnpinnedBytes)

	_, plain, _ := runVerify(t, "--root", root, "--lock", lock)
	require.NotContains(t, plain, "captured", "without --acquisitions the report is unchanged")
}

func TestVerifyCommandErrors(t *testing.T) {
	root := writeRoot(t, verifyStatus)
	lock := writeFile(t, "lock.yaml", verifyLock)
	noDpkg := writeRoot(t, "Package: bash\nStatus: install ok installed\nArchitecture: amd64\nVersion: 5.2\n")

	tests := []struct {
		name     string
		args     []string
		wantExit int
		wantErr  string
	}{
		{"no lock", []string{"--root", root}, 2, "NVKE-OS-E-USAGE"},
		{"unreadable lock", []string{"--root", root, "--lock", filepath.Join(t.TempDir(), "none")}, 11, "NVKE-OS-E-INPUT"},
		{"not a lock", []string{"--root", root, "--lock", writeFile(t, "x.yaml", "kind: Release\n")}, 11, "NVKE-OS-E-INPUT"},
		{"no status database", []string{"--root", t.TempDir(), "--lock", lock}, 2, "no dpkg status database"},
		{"architecture the lock lacks", []string{"--root", root, "--lock", lock, "--arch", "arm64"}, 11, "no packages for the architecture"},
		{"architecture cannot be inferred", []string{"--root", noDpkg, "--lock", lock}, 2, "pass --arch"},
		{"layout without a spec", []string{"--root", root, "--lock", lock, "--layout", "lvm"}, 2, "--layout needs --spec"},
		{"unknown layout", []string{"--root", root, "--lock", lock, "--spec", filepath.Join("..", "..", "release", "26.04.yaml"), "--layout", "zfs"}, 2, "not a layout of the spec"},
		{"unreadable capture", []string{"--root", root, "--lock", lock, "--acquisitions", filepath.Join(t.TempDir(), "none")}, 11, "reading the capture"},
		{"not a capture", []string{"--root", root, "--lock", lock, "--acquisitions", writeFile(t, "x.tar", "{}")}, 11, "invalid apt acquisition capture"},
		{"capture for another architecture", []string{"--root", root, "--lock", lock, "--acquisitions", writeCapture(t, "arm64", [3]string{"bash", "5.2", "bash"})}, 11, "capture is for another architecture"},
		{"unreadable spec", []string{"--root", root, "--lock", lock, "--spec", filepath.Join(t.TempDir(), "none")}, 11, "loading the spec"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runVerify(t, tc.args...)
			require.Equal(t, tc.wantExit, code, "stdout=%q stderr=%q", stdout, stderr)
			require.Contains(t, stderr, tc.wantErr)
		})
	}
}

func TestManifestJoinsTheLockSHA256(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	// bash is installed at the locked version, so it takes the digest. snapd is
	// installed at 2.68 against a lock at 2.0, so it drifted and takes none.
	lockYAML := strings.Replace(verifyLock,
		`{name: bash, arch: amd64, version: "5.2", origin: ubuntu}`,
		`{name: bash, arch: amd64, version: "5.3", origin: ubuntu, sha256: "`+sum+`"}`, 1)
	lockYAML += `    - {name: snapd, arch: amd64, version: "2.0", origin: ubuntu, sha256: "` + strings.Repeat("cd", 32) + `"}` + "\n"
	lock := writeFile(t, "lock.yaml", lockYAML)
	root := writeRoot(t, verifyStatus)

	run := func(args ...string) (int, string, string) {
		app := oscli.NewApp("nvke-os", "test", "v1.2.3", oscli.ManifestCommand())
		var stdout, stderr bytes.Buffer
		code := oscli.Run(context.Background(), app, append([]string{"nvke-os", "manifest", "--root", root, "--format", "json"}, args...), &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}

	code, stdout, stderr := run("--lock", lock)
	require.Equal(t, 0, code, stderr)
	var got struct {
		Packages []struct {
			Name       string `json:"name"`
			LockSHA256 string `json:"lockSha256"`
		} `json:"packages"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &got))
	sums := map[string]string{}
	for _, p := range got.Packages {
		sums[p.Name] = p.LockSHA256
	}
	require.Equal(t, map[string]string{"bash": sum, "dpkg": "", "snapd": ""}, sums,
		"only a package installed at the version the lock pins carries a digest; a drifted one carries none")

	_, plain, _ := run()
	require.NotContains(t, plain, "lockSha256", "without --lock the result is unchanged")

	code, _, stderr = run("--lock", lock, "--arch", "arm64")
	require.Equal(t, 11, code)
	require.Contains(t, stderr, "no packages for arm64")
}

// TestVerifyAgainstTheExampleLock reads the lock in the shape `nvke-os lock`
// writes, with digests, sizes, filenames, layouts and streams, so a change to
// the lock format that breaks the reader fails here and not on a node. The
// image is the lock's own amd64 list, so the right comparison finds nothing.
func TestVerifyAgainstTheExampleLock(t *testing.T) {
	lockPath := filepath.Join("..", "..", "docs", "examples", "26.04.lock.yaml")
	data, err := os.ReadFile(lockPath)
	require.NoError(t, err)
	lock, err := release.ParseLock(data)
	require.NoError(t, err)

	var status strings.Builder
	var layoutOnly string
	for _, p := range lock.Packages["amd64"] {
		version := p.Version
		if version == "" {
			version = "0.0.0-built-from-commit"
		}
		fmt.Fprintf(&status, "Package: %s\nStatus: install ok installed\nArchitecture: %s\nVersion: %s\n\n", p.Name, p.Arch, version)
		if len(p.Layouts) > 0 {
			layoutOnly = p.Name
		}
	}
	require.NotEmpty(t, layoutOnly, "the example lock has a layout-only package")
	root := writeRoot(t, status.String())

	code, stdout, stderr := runVerify(t, "--root", root, "--lock", lockPath, "--arch", "amd64", "--format", "json")
	require.Equal(t, 0, code, stderr)
	var report verify.Report
	require.NoError(t, json.Unmarshal([]byte(stdout), &report))
	require.Empty(t, report.Findings, "an image that is the lock's list matches it")
	require.Equal(t, lock.Metadata.Series, report.Series)
	require.Equal(t, lock.Inputs.Ubuntu.Snapshot, report.Snapshot)
	require.Positive(t, report.Summary.Expected)
}
