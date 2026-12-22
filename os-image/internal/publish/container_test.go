// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package publish_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/containertest"
)

const (
	nvkeOSPackage = "github.com/dsx-ai-factory/nvke/os-image/cmd/nvke-os"
	// hostPackages is os-image/packages, relative to this package.
	hostPackages = "../../packages"
	// ctrNVKEOS is the nvke-os binary in the container.
	ctrNVKEOS = "/usr/local/bin/nvke-os"
	// ctrDir holds everything the test writes in the container, the fixture
	// debs aside.
	ctrDir = "/srv/nvke-publish"
	// ctrPackages is the --packages-dir every run is given.
	ctrPackages = ctrDir + "/packages"
	// imageVersion is the --version of every run, as git describe prints it.
	imageVersion = "v1.2.3-4-gabcdef0"
	// keyringName is the public key file in a repository's root.
	keyringName = "nvke-archive-keyring.gpg"
	// fixtureVersion is the Version of every fixture deb.
	fixtureVersion = "1.0"
	// sourceDateEpoch is the SOURCE_DATE_EPOCH a build shell may export. The
	// Release file's Date must not come from it.
	sourceDateEpoch = "315532800"
)

// lockKinds are the package directories whose locks select the catalog.
var lockKinds = []string{"kubeadm-distro", "cni-calico", "cni-ovn"}

// mainFixtures are the fixtures outside the catalog.
var mainFixtures = []string{"nvke-agent", "spire-agent"}

// signatureFailures are the phrases, one of which apt prints on stderr when
// it refuses a suite's signature. On both bases a changed InRelease or
// Release prints BADSIG and another key NO_PUBKEY, in a warning that 24.04
// starts "GPG error" and 26.04 "OpenPGP signature verification failed", and
// then the error "The repository '<url> <suite> InRelease' is not signed"
// (Release when InRelease is missing).
var signatureFailures = []string{"is not signed", "BADSIG", "NO_PUBKEY", "OpenPGP signature verification failed"}

// fixtures are the packages a base's container is given debs for.
type fixtures struct {
	// main and kubernetes are the packages each component must hold.
	main, kubernetes []string
	// kubeadm are the nvke-kubeadm-distro packages.
	kubeadm []string
}

// lockedFixtures returns the packages that the locks for arch under
// hostPackages stand for, by catalog's mapping, and the main fixtures.
func lockedFixtures(t *testing.T, arch string) fixtures {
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
		return names
	}
	vStream := func(kind, lock string) string {
		x, ok := strings.CutPrefix(lock, "v")
		require.True(t, ok, "%s lock %s.lock does not start with v", kind, lock)
		return x
	}
	f := fixtures{main: slices.Clone(mainFixtures)}
	for _, lock := range locks("kubeadm-distro") {
		f.kubeadm = append(f.kubeadm, "nvke-kubeadm-distro-"+vStream("kubeadm-distro", lock))
	}
	f.kubernetes = slices.Clone(f.kubeadm)
	for _, lock := range locks("cni-calico") {
		x := vStream("cni-calico", lock)
		f.main = append(f.main, "nvke-cni-calico-manifests-"+x)
		f.kubernetes = append(f.kubernetes, "nvke-cni-calico-manifests-"+x, "nvke-cni-calico-images-"+x)
	}
	for _, lock := range locks("cni-ovn") {
		s := strings.TrimPrefix(lock, "v")
		f.kubernetes = append(f.kubernetes, "nvke-cni-ovn-charts-"+s, "nvke-cni-ovn-images-"+s)
	}
	slices.Sort(f.main)
	slices.Sort(f.kubernetes)
	slices.Sort(f.kubeadm)
	return f
}

// fixtureFile is the one file the fixture deb of pkg ships, and fixtureContent
// what it holds.
func fixtureFile(pkg string) string    { return "/usr/share/nvke-publish-test/" + pkg }
func fixtureContent(pkg string) string { return "nvke publish fixture " + pkg + "\n" }

// publishResult is the part of the verb's JSON result the test reads.
type publishResult struct {
	Suite      string `json:"suite"`
	Keyring    string `json:"keyring"`
	Components struct {
		Main       []struct{ Package string } `json:"main"`
		Kubernetes []struct{ Package string } `json:"kubernetes"`
	} `json:"components"`
}

// runPublish runs nvke-os publish of debs to out with --format json, under
// umask 077 and with SOURCE_DATE_EPOCH set.
func runPublish(t *testing.T, c *containertest.Container, debs, out string) containertest.Result {
	t.Helper()
	return c.Exec(t, "sh", "-c", `umask 077 && exec "$@"`, "sh",
		"env", "SOURCE_DATE_EPOCH="+sourceDateEpoch, ctrNVKEOS, "publish",
		"--debs", debs, "--out", out, "--version", imageVersion, "--arch", runtime.GOARCH,
		"--packages-dir", ctrPackages, "--format", "json")
}

// clock returns the container's clock in Unix seconds.
func clock(t *testing.T, c *containertest.Container) int64 {
	t.Helper()
	s, err := strconv.ParseInt(strings.TrimSpace(c.MustExec(t, "date", "-u", "+%s")), 10, 64)
	require.NoError(t, err)
	return s
}

// treeEntry is one entry under a published repository.
type treeEntry struct{ kind, mode string }

// tree returns every entry under root, root included as "", by its slash path
// relative to root, with find's type letter and octal mode.
func tree(t *testing.T, c *containertest.Container, root string) map[string]treeEntry {
	t.Helper()
	entries := map[string]treeEntry{}
	for line := range strings.Lines(c.MustExec(t, "find", root, "-printf", `%y %m %P\n`)) {
		f := strings.SplitN(strings.TrimSuffix(line, "\n"), " ", 3)
		require.Len(t, f, 3, "find printed %q", line)
		entries[f[2]] = treeEntry{kind: f[0], mode: f[1]}
	}
	return entries
}

// packageNames returns the Package of each stanza of a Packages index, sorted.
func packageNames(index string) []string {
	var names []string
	for line := range strings.Lines(index) {
		if name, ok := strings.CutPrefix(line, "Package: "); ok {
			names = append(names, strings.TrimSpace(name))
		}
	}
	slices.Sort(names)
	return names
}

// resultNames returns the Package of each deb of a JSON component, sorted.
func resultNames(debs []struct{ Package string }) []string {
	names := []string{}
	for _, d := range debs {
		names = append(names, d.Package)
	}
	slices.Sort(names)
	return names
}

// setSource empties apt's lists and makes line the only apt source.
func setSource(t *testing.T, c *containertest.Container, line string) {
	t.Helper()
	c.MustExec(t, "sh", "-c", `rm -rf /etc/apt/sources.list /etc/apt/sources.list.d/* /var/lib/apt/lists/* &&
mkdir -p /etc/apt/sources.list.d && printf '%s\n' "$1" >/etc/apt/sources.list.d/nvke.list`, "sh", line)
}

// sourceLine is the apt source of suite at url, verified against keyring.
func sourceLine(keyring, url, suite string) string {
	return fmt.Sprintf("deb [signed-by=%s] %s %s main kubernetes", keyring, url, suite)
}

// warningsNaming returns the warnings apt printed that name suite.
func warningsNaming(r containertest.Result, suite string) []string {
	var found []string
	for line := range strings.Lines(r.Stdout + r.Stderr) {
		if strings.HasPrefix(line, "W:") && strings.Contains(line, suite) {
			found = append(found, line)
		}
	}
	return found
}

// flipHashByte changes one character of the first SHA256 hash line in the
// container file ctrPath to another hex digit.
func flipHashByte(t *testing.T, c *containertest.Container, ctrPath string) {
	t.Helper()
	host := filepath.Join(t.TempDir(), path.Base(ctrPath))
	c.CopyOut(t, ctrPath, host)
	b, err := os.ReadFile(host)
	require.NoError(t, err)
	lines := strings.SplitAfter(string(b), "\n")
	i := slices.Index(lines, "SHA256:\n")
	require.NotEqual(t, -1, i, "%s has no SHA256 field:\n%s", ctrPath, b)
	require.Less(t, i+1, len(lines))
	hash := []byte(lines[i+1])
	require.True(t, len(hash) > 1 && hash[0] == ' ', "%s: %q is not a hash line", ctrPath, hash)
	if hash[1] == '0' {
		hash[1] = '1'
	} else {
		hash[1] = '0'
	}
	lines[i+1] = string(hash)
	require.NoError(t, os.WriteFile(host, []byte(strings.Join(lines, "")), 0o644))
	c.CopyIn(t, host, ctrPath)
}

// TestContainers runs nvke-os publish against the real dpkg-deb, reprepro and
// gpg in a container of every base, then has that base's apt install from the
// repository and refuse it once tampered with.
func TestContainers(t *testing.T) {
	rt := containertest.Runtime(t)
	t.Parallel()
	bin := containertest.Binary(t, nvkeOSPackage)
	arch := runtime.GOARCH
	want := lockedFixtures(t, arch)
	suite := "nvke-" + imageVersion

	for _, base := range containertest.Bases {
		t.Run(containertest.BaseName(base), func(t *testing.T) {
			t.Parallel()
			c := containertest.Start(t, rt, containertest.ToolImage(t, rt, base))
			c.CopyIn(t, bin, ctrNVKEOS)
			for _, kind := range lockKinds {
				c.CopyIn(t, filepath.Join(hostPackages, kind, "lock"), path.Join(ctrPackages, kind, "lock"))
			}
			debFiles := map[string]string{}
			for _, pkg := range slices.Concat(mainFixtures, want.kubernetes) {
				debFiles[pkg] = c.BuildDeb(t, containertest.Deb{
					Package: pkg, Version: fixtureVersion, Architecture: arch,
					Files: map[string]string{fixtureFile(pkg): fixtureContent(pkg)},
				})
			}
			debs := path.Dir(debFiles["nvke-agent"])
			out := ctrDir + "/repo"
			keyring := out + "/" + keyringName
			dist := path.Join(out, "dists", suite)

			before := clock(t, c)
			r := runPublish(t, c, debs, out)
			after := clock(t, c)

			require.Equal(t, 0, r.Code, "publish: stdout:\n%s\nstderr:\n%s", r.Stdout, r.Stderr)
			var result publishResult
			require.NoError(t, json.Unmarshal([]byte(r.Stdout), &result), r.Stdout)
			assert.Equal(t, suite, result.Suite)
			assert.Equal(t, keyring, result.Keyring)
			assert.Equal(t, want.main, resultNames(result.Components.Main), "the JSON's main component")
			assert.Equal(t, want.kubernetes, resultNames(result.Components.Kubernetes), "the JSON's kubernetes component")

			entries := tree(t, c, out)
			var top []string
			for rel, e := range entries {
				if rel != "" && !strings.Contains(rel, "/") {
					top = append(top, rel)
				}
				switch e.kind {
				case "d":
					assert.Equal(t, "755", e.mode, "directory %q", rel)
				case "f":
					assert.Equal(t, "644", e.mode, "file %q", rel)
				default:
					t.Errorf("%q is neither a directory nor a regular file: type %s", rel, e.kind)
				}
			}
			slices.Sort(top)
			assert.Equal(t, []string{"dists", keyringName, "pool"}, top, "the repository's top level")
			for _, name := range []string{"Release", "InRelease", "Release.gpg"} {
				assert.Equal(t, "f", entries["dists/"+suite+"/"+name].kind, "dists/%s/%s", suite, name)
			}
			for component, pkgs := range map[string][]string{"main": want.main, "kubernetes": want.kubernetes} {
				index := c.MustExec(t, "cat", path.Join(dist, component, "binary-"+arch, "Packages"))
				assert.Equal(t, pkgs, packageNames(index), "%s/binary-%s/Packages", component, arch)
			}
			var date string
			for line := range strings.Lines(c.MustExec(t, "cat", path.Join(dist, "Release"))) {
				if v, ok := strings.CutPrefix(line, "Date: "); ok {
					date = strings.TrimSpace(v)
				}
			}
			released, err := time.Parse(time.RFC1123, date)
			require.NoError(t, err, "the Release file's Date")
			assert.True(t, before <= released.Unix() && released.Unix() <= after,
				"the Release file's Date %s (%d) lies between the clock readings %d and %d", date, released.Unix(), before, after)
			assert.Empty(t, c.MustExec(t, "sh", "-c",
				`for p in /tmp/nvke-gpg-* /tmp/nvke-reprepro-* /root/.gnupg; do if [ -e "$p" ] || [ -L "$p" ]; then echo "$p"; fi; done`),
				"left behind by publish")

			kubeadm := want.kubeadm[0]
			setSource(t, c, sourceLine(keyring, c.Serve(t, out), suite))
			update := c.Exec(t, "apt-get", "update")
			require.Equal(t, 0, update.Code, "apt-get update: stdout:\n%s\nstderr:\n%s", update.Stdout, update.Stderr)
			assert.Empty(t, warningsNaming(update, suite), "apt-get update: stdout:\n%s\nstderr:\n%s", update.Stdout, update.Stderr)
			c.MustExec(t, "env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", "nvke-agent", kubeadm)
			for _, pkg := range []string{"nvke-agent", kubeadm} {
				assert.Equal(t, fixtureContent(pkg), c.MustExec(t, "cat", fixtureFile(pkg)), "the file %s installs", pkg)
			}
			// Installed, nvke-agent would stay an install candidate without
			// any source.
			c.MustExec(t, "dpkg", "--purge", "nvke-agent", kubeadm)

			other := ctrDir + "/other"
			r = runPublish(t, c, debs, other)
			require.Equal(t, 0, r.Code, "the second publish: stdout:\n%s\nstderr:\n%s", r.Stdout, r.Stderr)

			tests := []struct {
				name    string
				tamper  func(t *testing.T, dist string)
				keyring string
				// valid says apt must accept the suite.
				valid bool
			}{
				{
					name:    "InRelease hash line changed",
					tamper:  func(t *testing.T, dist string) { flipHashByte(t, c, path.Join(dist, "InRelease")) },
					keyring: keyring,
				},
				{
					name: "InRelease removed and Release changed",
					tamper: func(t *testing.T, dist string) {
						c.MustExec(t, "rm", path.Join(dist, "InRelease"))
						flipHashByte(t, c, path.Join(dist, "Release"))
					},
					keyring: keyring,
				},
				{
					name:    "InRelease removed and Release unchanged",
					tamper:  func(t *testing.T, dist string) { c.MustExec(t, "rm", path.Join(dist, "InRelease")) },
					keyring: keyring,
					valid:   true,
				},
				{
					name:    "signed by another key",
					keyring: other + "/" + keyringName,
				},
			}
			for i, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					copied := fmt.Sprintf("%s/case-%d", ctrDir, i)
					c.MustExec(t, "cp", "-a", out, copied)
					if tc.tamper != nil {
						tc.tamper(t, path.Join(copied, "dists", suite))
					}
					setSource(t, c, sourceLine(tc.keyring, c.Serve(t, copied), suite))

					update := c.Exec(t, "apt-get", "update")
					simulate := c.Exec(t, "apt-get", "install", "--simulate", "nvke-agent")

					logs := fmt.Sprintf("apt-get update: exit %d\nstdout:\n%s\nstderr:\n%s", update.Code, update.Stdout, update.Stderr)
					if tc.valid {
						require.Equal(t, 0, update.Code, logs)
						assert.Empty(t, warningsNaming(update, suite), logs)
						assert.Contains(t, update.Stdout, "Release.gpg", "fetched through Release.gpg: %s", logs)
						assert.Equal(t, 0, simulate.Code, "nvke-agent has an install candidate: %s", simulate.Stderr)
						return
					}
					assert.NotEqual(t, 0, update.Code, logs)
					assert.Contains(t, update.Stderr, suite, logs)
					assert.True(t, slices.ContainsFunc(signatureFailures, func(p string) bool { return strings.Contains(update.Stderr, p) }),
						"stderr names a signature failure, one of %q: %s", signatureFailures, logs)
					assert.NotEqual(t, 0, simulate.Code, "nvke-agent has no install candidate: %s", simulate.Stdout)
				})
			}

			t.Run("a locked deb missing", func(t *testing.T) {
				parent := ctrDir + "/missing"
				missingDebs := parent + "/debs"
				missingOut := parent + "/repo"
				c.MustExec(t, "mkdir", "-p", parent)
				c.MustExec(t, "cp", "-a", debs, missingDebs)
				c.MustExec(t, "rm", path.Join(missingDebs, path.Base(debFiles[kubeadm])))
				listing := c.MustExec(t, "ls", "-A", parent)

				r := runPublish(t, c, missingDebs, missingOut)

				assert.Equal(t, 11, r.Code, "stderr:\n%s", r.Stderr)
				assert.Contains(t, r.Stderr, "NVKE-OS-E-INPUT")
				assert.Contains(t, r.Stderr, kubeadm, "names the missing package")
				assert.NotEqual(t, 0, c.Exec(t, "sh", "-c", `test -e "$1" || test -L "$1"`, "sh", missingOut).Code,
					"nothing exists at --out")
				assert.Equal(t, listing, c.MustExec(t, "ls", "-A", parent), "the parent's listing")
			})
		})
	}
}

// TestContainersLocked publishes with --lock against the real reprepro, with
// made-up Ubuntu debs served as a snapshot, then has apt install the base and
// a layout package from the suite alone.
func TestContainersLocked(t *testing.T) {
	rt := containertest.Runtime(t)
	t.Parallel()
	bin := containertest.Binary(t, nvkeOSPackage)
	arch := runtime.GOARCH
	want := lockedFixtures(t, arch)
	suite := "nvke-" + imageVersion
	const snapshot = "20260101T000000Z"
	// ubuntuFixtures are served as the snapshot; only the first two are locked.
	ubuntuFixtures := []containertest.Deb{
		{Package: "nvke-fx-lib", Version: fixtureVersion, Architecture: arch},
		{Package: "nvke-fx-luks", Version: fixtureVersion, Architecture: arch, Depends: []string{"nvke-fx-lib"}},
		{Package: "nvke-fx-unlocked", Version: fixtureVersion, Architecture: arch},
	}

	for _, base := range containertest.Bases {
		t.Run(containertest.BaseName(base), func(t *testing.T) {
			t.Parallel()
			c := containertest.Start(t, rt, containertest.ToolImage(t, rt, base))
			c.CopyIn(t, bin, ctrNVKEOS)
			for _, kind := range lockKinds {
				c.CopyIn(t, filepath.Join(hostPackages, kind, "lock"), path.Join(ctrPackages, kind, "lock"))
			}
			pool := ctrDir + "/archive/" + snapshot + "/pool"
			c.MustExec(t, "mkdir", "-p", pool)
			var entries []string
			for _, d := range ubuntuFixtures {
				d.Files = map[string]string{fixtureFile(d.Package): fixtureContent(d.Package)}
				built := c.BuildDeb(t, d)
				c.MustExec(t, "mv", built, pool)
				file := path.Join(pool, path.Base(built))
				sum := strings.Fields(c.MustExec(t, "sha256sum", file))[0]
				size := strings.TrimSpace(c.MustExec(t, "stat", "-c", "%s", file))
				layouts := ""
				if d.Package == "nvke-fx-luks" {
					layouts = "layouts: [lvm-luks], "
				}
				if d.Package != "nvke-fx-unlocked" {
					entries = append(entries, fmt.Sprintf(`{name: %s, arch: %s, version: "%s", origin: ubuntu, %ssize: %s, sha256: "%s", filename: pool/%s}`,
						d.Package, arch, fixtureVersion, layouts, size, sum, path.Base(built)))
				}
			}
			var debFile string
			for _, pkg := range slices.Concat(mainFixtures, want.kubernetes) {
				debFile = c.BuildDeb(t, containertest.Deb{
					Package: pkg, Version: fixtureVersion, Architecture: arch,
					Files: map[string]string{fixtureFile(pkg): fixtureContent(pkg)},
				})
			}
			c.BuildDeb(t, containertest.Deb{
				Package: "nvke-node-base", Version: fixtureVersion, Architecture: "all",
				Depends: []string{"nvke-fx-lib", "nvke-agent"},
			})
			for _, pkg := range want.main {
				origin := "local/nvke"
				if strings.HasPrefix(pkg, "nvke-cni-calico-manifests-") {
					origin = "lock/cni-calico"
				}
				entries = append(entries, fmt.Sprintf("{name: %s, arch: %s, origin: %s}", pkg, arch, origin))
			}
			entries = append(entries, "{name: nvke-node-base, arch: all, origin: render}")
			url := c.Serve(t, ctrDir+"/archive")
			lock := fmt.Sprintf("apiVersion: nvke.dev/v1\nkind: Lock\ninputs:\n  ubuntu: {archive: %q, snapshot: %q}\npackages:\n  %s:\n    - %s\n",
				url, snapshot, arch, strings.Join(entries, "\n    - "))
			hostLock := filepath.Join(t.TempDir(), "lock.yaml")
			require.NoError(t, os.WriteFile(hostLock, []byte(lock), 0o644))
			c.CopyIn(t, hostLock, ctrDir+"/lock.yaml")
			out := ctrDir + "/repo"

			r := c.Exec(t, ctrNVKEOS, "publish", "--debs", path.Dir(debFile), "--out", out, "--version", imageVersion,
				"--arch", arch, "--packages-dir", ctrPackages, "--lock", ctrDir+"/lock.yaml", "--format", "json")

			require.Equal(t, 0, r.Code, "publish: stdout:\n%s\nstderr:\n%s", r.Stdout, r.Stderr)
			index := c.MustExec(t, "cat", path.Join(out, "dists", suite, "main", "binary-"+arch, "Packages"))
			wantMain := slices.Concat(want.main, []string{"nvke-fx-lib", "nvke-fx-luks", "nvke-node-base"})
			slices.Sort(wantMain)
			assert.Equal(t, wantMain, packageNames(index), "main holds exactly the locked set")

			setSource(t, c, sourceLine(out+"/"+keyringName, c.Serve(t, out), suite))
			update := c.Exec(t, "apt-get", "update")
			require.Equal(t, 0, update.Code, "apt-get update: stdout:\n%s\nstderr:\n%s", update.Stdout, update.Stderr)
			c.MustExec(t, "env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", "nvke-node-base", "nvke-fx-luks")
			for _, pkg := range []string{"nvke-fx-lib", "nvke-fx-luks", "nvke-agent"} {
				assert.Equal(t, fixtureContent(pkg), c.MustExec(t, "cat", fixtureFile(pkg)), "the file %s installs", pkg)
			}
		})
	}
}

// TestContainersWithoutCalico exercises both publication paths with signed apt indexes.
func TestContainersWithoutCalico(t *testing.T) {
	rt := containertest.Runtime(t)
	bin := containertest.Binary(t, nvkeOSPackage)
	arch := runtime.GOARCH
	want := lockedFixtures(t, arch)
	want.kubernetes = slices.DeleteFunc(want.kubernetes, func(p string) bool { return strings.HasPrefix(p, "nvke-cni-calico-") })
	for _, base := range containertest.Bases {
		for _, locked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/locked=%t", containertest.BaseName(base), locked), func(t *testing.T) {
				c := containertest.Start(t, rt, containertest.ToolImage(t, rt, base))
				c.CopyIn(t, bin, ctrNVKEOS)
				for _, kind := range []string{"kubeadm-distro", "cni-ovn"} {
					c.CopyIn(t, filepath.Join(hostPackages, kind, "lock"), path.Join(ctrPackages, kind, "lock"))
				}
				var deb string
				var ovn string
				for _, pkg := range slices.Concat(mainFixtures, want.kubernetes) {
					deb = c.BuildDeb(t, containertest.Deb{Package: pkg, Version: fixtureVersion, Architecture: arch, Files: map[string]string{fixtureFile(pkg): fixtureContent(pkg)}})
					if strings.HasPrefix(pkg, "nvke-cni-ovn-charts-") {
						ovn = pkg
					}
				}
				require.NotEmpty(t, ovn)
				out := ctrDir + "/repo"
				args := []string{ctrNVKEOS, "publish", "--debs", path.Dir(deb), "--out", out, "--version", imageVersion, "--arch", arch, "--packages-dir", ctrPackages, "--without-calico", "--format", "json"}
				if locked {
					entries := []string{}
					for _, pkg := range mainFixtures {
						entries = append(entries, fmt.Sprintf("{name: %s, arch: %s, origin: local/nvke}", pkg, arch))
					}
					lock := fmt.Sprintf("apiVersion: nvke.dev/v1\nkind: Lock\ninputs:\n  ubuntu: {archive: %q, snapshot: %q}\npackages:\n  %s:\n    - %s\n", "https://example.invalid", "20260101T000000Z", arch, strings.Join(entries, "\n    - "))
					host := filepath.Join(t.TempDir(), "lock.yaml")
					require.NoError(t, os.WriteFile(host, []byte(lock), 0o644))
					c.CopyIn(t, host, ctrDir+"/lock.yaml")
					args = append(args, "--lock", ctrDir+"/lock.yaml")
				}
				r := c.Exec(t, args...)
				require.Equal(t, 0, r.Code, "stdout=%s stderr=%s", r.Stdout, r.Stderr)
				suite := "nvke-" + imageVersion
				for _, component := range []string{"main", "kubernetes"} {
					index := c.MustExec(t, "cat", path.Join(out, "dists", suite, component, "binary-"+arch, "Packages"))
					assert.NotContains(t, index, "nvke-cni-calico-")
				}
				assert.NotContains(t, c.MustExec(t, "find", path.Join(out, "pool"), "-type", "f"), "nvke-cni-calico-")
				setSource(t, c, sourceLine(out+"/"+keyringName, c.Serve(t, out), suite))
				update := c.Exec(t, "apt-get", "update")
				require.Equal(t, 0, update.Code, "stdout=%s stderr=%s", update.Stdout, update.Stderr)
				assert.Empty(t, warningsNaming(update, suite))
				sim := c.Exec(t, "apt-get", "install", "--simulate", ovn)
				require.Equal(t, 0, sim.Code, "stdout=%s stderr=%s", sim.Stdout, sim.Stderr)
			})
		}
	}
}
