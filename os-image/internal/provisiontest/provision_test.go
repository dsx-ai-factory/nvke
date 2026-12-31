// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package provisiontest_test

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/containertest"
)

// results is where imageTests writes what each run of the image tests printed
// and how it exited.
const results = ctrDir + "/image-tests"

// imageTests stands in for provision.sh's image-tests block, at its place in
// the script. It runs test_ubuntu_snapshot.py three times: with
// NVKE_BUILD_SOURCE_URI as provision.sh passes it, unset, and empty. apt's
// installed state is narrowed to the
// packages the blocks installed, since the tool image's own packages have no
// source. Each run's output and exit status go to files; the section never
// fails the script.
const imageTests = `mkdir -p ` + results + `
dpkg-query -s "${build_packages[@]}" >` + results + `/status
printf 'Dir::State::status "%s";\n' ` + results + `/status >` + results + `/apt.conf
for run in set unset empty; do
  case "${run}" in
    set) uri=(NVKE_BUILD_SOURCE_URI="${nvke_build_source_uri}") ;;
    unset) uri=(-u NVKE_BUILD_SOURCE_URI) ;;
    empty) uri=(NVKE_BUILD_SOURCE_URI=) ;;
  esac
  status=0
  env "${uri[@]}" APT_CONFIG=` + results + `/apt.conf UBUNTU_SNAPSHOT_URI=` + snapshot + ` \
    python3 /var/tmp/test_ubuntu_snapshot.py >"` + results + `/${run}.log" 2>&1 || status=$?
  echo "${status}" >"` + results + `/${run}.status"
done
`

// snapshotSources is a deb822 snapshot source, as test_provision.py's
// fixture has it.
const snapshotSources = `Types: deb
URIs: ` + snapshot + `
Suites: noble noble-updates noble-backports
Components: main restricted universe multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
`

// flipScript changes one hex digit of the first SHA256 hash line in the file
// argv[1].
const flipScript = `import sys
path = sys.argv[1]
text = bytearray(open(path, "rb").read())
i = text.index(b"\nSHA256:\n ") + len(b"\nSHA256:\n ")
text[i] = ord("1") if text[i] == ord("0") else ord("0")
open(path, "wb").write(text)
`

// TestFullProvisioning publishes a suite for every locked stream but one, runs
// provision.sh's blocks in one shell as the bake does, then boot-smoke's
// checks against what they left.
func TestFullProvisioning(t *testing.T) {
	rt := containertest.Runtime(t)
	t.Parallel()
	bin := containertest.Binary(t, nvkeOSPackage)
	arch := runtime.GOARCH
	l := lockedPackages(t, arch)
	require.GreaterOrEqual(t, len(l.streams), 2, "a stream to publish and one to withhold")
	// Publish refuses a stream deb that no selected lock names, so the
	// withheld stream gets no fixture.
	published, withheld := l.streams[:len(l.streams)-1], l.streams[len(l.streams)-1]
	installed := slices.Clone(mainFixtures)

	// The steps run in provision.sh's order: the image tests fail if the script
	// runs them after the build source stops or the apt lists go.
	provisioning := append([]string{provisionPrelude}, inScriptOrder(t, hostProvision, map[string]string{
		"nvke-catalog":              block(t, hostProvision, "nvke-catalog"),
		"nvke-build-source":         block(t, hostProvision, "nvke-build-source"),
		"image-tests":               imageTests,
		"nvke-build-source-cleanup": block(t, hostProvision, "nvke-build-source-cleanup"),
		"apt-lists-removal":         block(t, hostProvision, "apt-lists-removal"),
	})...)
	expectations := []string{
		"set -euo pipefail\nNVKE_PUBLISHED_REPO=$1\nimage_arch=$(dpkg --print-architecture)\n",
		block(t, hostBootSmoke, "published-expectations"),
		`printf '%s\n%s\n' "${published_agent_version}" "${published_streams}"` + "\n",
	}
	catalogCheck := []string{
		"set -euo pipefail\nsudo() { \"$@\"; }\nexpected_agent_version=$1\nexpected_streams=$2\n",
		block(t, hostBootSmoke, "catalog-check"),
	}
	sourcesCheck := []string{"set -euo pipefail\nubuntu_source=snapshot\ninstall_from_suite=0\nexpected_snapshot=$1\n", block(t, hostBootSmoke, "apt-sources-check")}

	for _, base := range containertest.Bases {
		t.Run(containertest.BaseName(base), func(t *testing.T) {
			t.Parallel()
			c := start(t, rt, base, bin)
			debs := buildDebs(t, c, slices.Concat(mainFixtures, packages(published), l.ovn)...)
			publish(t, c, path.Dir(debs["nvke-agent"]), published)
			c.CopyIn(t, hostSnapshotTest, "/var/tmp/test_ubuntu_snapshot.py")

			r := c.Exec(t, "bash", script(t, c, "provisioning.sh", provisioning...))
			require.Equal(t, 0, r.Code, "provisioning: %s", logs(r))

			installedPackages := c.MustExec(t, "dpkg-query", "-W", "-f=${Package} ${Status}\n")
			assert.NotContains(t, installedPackages, "nvke-cni-calico")
			assert.NotContains(t, installedPackages, "nke-cni-calico")
			absence := script(t, c, "calico-absence.sh", "set -euo pipefail\nsudo() { \"$@\"; }\n", block(t, hostBootSmoke, "calico-absence-check"))
			c.MustExec(t, "bash", absence)
			for _, pkg := range installed {
				assert.Equal(t, "install ok installed", c.MustExec(t, "dpkg-query", "-W", "-f=${Status}", pkg), pkg)
				assert.Equal(t, fixtureContent(pkg), c.MustExec(t, "cat", fixtureFile(pkg)), "the file %s installs", pkg)
			}
			assert.Equal(t, "1\n", c.MustExec(t, "cat", postinstRecord), "the NKE_AGENT_SKIP_START nvke-agent's postinst saw")
			assert.Empty(t, sourcesMatching(t, c, `127\.0\.0\.1`), "apt sources naming the build source")
			assertNoHTTPServer(t, c)
			assert.Empty(t, sourcesMatching(t, c, `trusted(=|:[[:space:]]*)yes`), "apt sources carrying trusted=yes")

			for _, run := range []string{"set", "unset", "empty"} {
				status := strings.TrimSpace(c.MustExec(t, "cat", results+"/"+run+".status"))
				log := c.MustExec(t, "cat", results+"/"+run+".log")
				if run == "set" {
					assert.Equal(t, "0", status, "the image tests with NVKE_BUILD_SOURCE_URI set:\n%s", log)
					continue
				}
				assert.NotEqual(t, "0", status, "the image tests with NVKE_BUILD_SOURCE_URI %s:\n%s", run, log)
				assert.Contains(t, log, "http://127.0.0.1:", "names the build source")
				assert.Contains(t, log, "nvke-agent:"+arch, "names the agent the build source installed")
			}

			c.MustExec(t, catalogUpdate...)

			t.Run("a published stream installs by name", func(t *testing.T) {
				pkg := published[0].pkg
				c.MustExec(t, "env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", pkg)
				assert.Equal(t, fixtureContent(pkg), c.MustExec(t, "cat", fixtureFile(pkg)), "the file %s installs", pkg)
			})

			t.Run("the catalog is pinned to 90", func(t *testing.T) {
				policy := c.MustExec(t, "apt-cache", "policy")
				assert.Regexp(t, regexp.MustCompile(`(?m)^ +90 file:/usr/lib/nvke/debs `), policy)
			})

			t.Run("the prekubeadm install of openvswitch-switch is a no-op", func(t *testing.T) {
				version := func() string {
					return c.MustExec(t, "dpkg-query", "-W", "-f=${Status} ${Version}", "doca-openvswitch-switch")
				}
				before := version()
				r := c.Exec(t, "env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", "--no-upgrade", "openvswitch-switch")
				require.Equal(t, 0, r.Code, "apt refuses the prekubeadm template's command: %s", logs(r))
				assert.Equal(t, before, version())
				assert.Equal(t, "install ok installed "+fixtureVersion, before)
			})

			r = c.Exec(t, "bash", script(t, c, "published-expectations.sh", expectations...), src+"/debs")
			require.Equal(t, 0, r.Code, "published-expectations: %s", logs(r))
			values := strings.Split(strings.TrimSuffix(r.Stdout, "\n"), "\n")
			require.Len(t, values, 2, "published-expectations printed %q", r.Stdout)
			agent, streams := values[0], values[1]
			assert.Equal(t, fixtureVersion, agent, "the published agent version")
			assert.Equal(t, strings.Join(packages(published), " "), streams, "the published streams")

			check := script(t, c, "catalog-check.sh", catalogCheck...)
			for _, tc := range []struct {
				name, agent, streams string
				// fails is what the check's error names; empty, it passes.
				fails string
			}{
				{name: "the published values pass", agent: agent, streams: streams},
				{
					name: "another agent version fails", agent: agent + ".1", streams: streams,
					fails: fmt.Sprintf("nvke-agent %s is installed, but the bake published %s.1", agent, agent),
				},
				{
					name: "the withheld stream fails", agent: agent, streams: streams + " " + withheld.pkg,
					fails: "the published stream " + withheld.pkg + " does not install from the catalog",
				},
			} {
				t.Run("catalog-check "+tc.name, func(t *testing.T) {
					r := c.Exec(t, "bash", check, tc.agent, tc.streams)
					if tc.fails == "" {
						assert.Equal(t, 0, r.Code, logs(r))
						return
					}
					assert.NotEqual(t, 0, r.Code, logs(r))
					assert.Contains(t, r.Stderr, tc.fails)
				})
			}

			local := c.MustExec(t, "cat", "/etc/apt/sources.list.d/nke-local.list")
			unsigned := regexp.MustCompile(`\[signed-by=\S+\] `).ReplaceAllString(local, "")
			require.NotEqual(t, local, unsigned, "nke-local.list has a signed-by option: %s", local)
			sources := script(t, c, "apt-sources-check.sh", sourcesCheck...)
			for i, tc := range []struct {
				name  string
				files map[string]string
				// fails is what the check's error names; empty, it passes.
				fails string
			}{
				{
					name:  "the snapshot and the catalog pass",
					files: map[string]string{"ubuntu.sources": snapshotSources, "nke-local.list": local},
				},
				{
					name: "a trusted=yes source fails",
					files: map[string]string{
						"ubuntu.sources": snapshotSources, "nke-local.list": local,
						// Another suite: apt refuses two Trusted values for one.
						"trusted.list": "deb [trusted=yes] " + snapshot + " noble-security main\n",
					},
					fails: snapshot + "/ carries trusted=yes",
				},
				{
					name:  "the catalog without signed-by fails",
					files: map[string]string{"ubuntu.sources": snapshotSources, "nke-local.list": unsigned},
					fails: "file:/usr/lib/nvke/debs/ is signed-by no keyring",
				},
				{
					name:  "no snapshot source fails",
					files: map[string]string{"nke-local.list": local},
					fails: "no apt source is the Ubuntu snapshot",
				},
			} {
				t.Run("apt-sources-check "+tc.name, func(t *testing.T) {
					conf := aptSources(t, c, fmt.Sprintf("%s/apt-sources-%d", ctrDir, i), tc.files)
					r := c.Exec(t, "env", "APT_CONFIG="+conf, "bash", sources, snapshot)
					if tc.fails == "" {
						assert.Equal(t, 0, r.Code, logs(r))
						return
					}
					assert.NotEqual(t, 0, r.Code, logs(r))
					assert.Contains(t, r.Stderr, tc.fails)
				})
			}

			t.Run("a changed byte in the catalog's InRelease fails", func(t *testing.T) {
				c.MustExec(t, "python3", "-c", flipScript, "/usr/lib/nvke/debs/dists/"+suite+"/InRelease")
				signatureFailure := func(output string) bool {
					return slices.ContainsFunc(signatureFailures, func(p string) bool { return strings.Contains(output, p) })
				}

				// The lists of the earlier updates are in place, as on a booted
				// image: apt keeps them, exits 0 and warns, and catalog-check
				// fails on the warning.
				r := c.Exec(t, "bash", check, agent, streams)
				assert.NotEqual(t, 0, r.Code, logs(r))
				assert.Contains(t, r.Stderr, "catalog-check: apt-get update of nke-local.list failed or warned", logs(r))
				assert.True(t, signatureFailure(r.Stderr), "catalog-check names a signature failure, one of %q: %s", signatureFailures, logs(r))

				// Without lists, as at the end of provision.sh, the update fails.
				c.MustExec(t, "sh", "-c", "rm -rf /var/lib/apt/lists/*")
				r = c.Exec(t, catalogUpdate...)
				assert.NotEqual(t, 0, r.Code, logs(r))
				assert.Contains(t, r.Stderr, suite, logs(r))
				assert.True(t, signatureFailure(r.Stderr), "the update names a signature failure, one of %q: %s", signatureFailures, logs(r))
			})
		})
	}
}

// aptSources makes dir in c an apt configuration whose source parts are files,
// by name, and returns its apt.conf there.
func aptSources(t *testing.T, c *containertest.Container, dir string, files map[string]string) string {
	t.Helper()
	host := t.TempDir()
	conf := fmt.Sprintf("Dir::Etc::sourcelist %q;\nDir::Etc::sourceparts %q;\n", dir+"/sources.list", dir+"/sources.list.d")
	writeFile(t, filepath.Join(host, "apt.conf"), conf)
	for name, content := range files {
		writeFile(t, filepath.Join(host, "sources.list.d", name), content)
	}
	c.CopyIn(t, host, dir)
	return dir + "/apt.conf"
}

// TestOneStream runs nvke-catalog against trees with no suite and with two,
// then publishes one stream without spire-agent: the build source's install
// fails, and the stream installs by its virtual name.
func TestOneStream(t *testing.T) {
	rt := containertest.Runtime(t)
	t.Parallel()
	bin := containertest.Binary(t, nvkeOSPackage)
	l := lockedPackages(t, runtime.GOARCH)
	one := l.streams[:1]
	catalogBlock := block(t, hostProvision, "nvke-catalog")
	buildBlock := block(t, hostProvision, "nvke-build-source")

	for _, base := range containertest.Bases {
		t.Run(containertest.BaseName(base), func(t *testing.T) {
			t.Parallel()
			c := start(t, rt, base, bin)
			catalog := script(t, c, "nvke-catalog.sh", provisionPrelude, catalogBlock)
			for _, suites := range [][]string{nil, {suite, suite + "-other"}} {
				t.Run(fmt.Sprintf("nvke-catalog with %d suites fails", len(suites)), func(t *testing.T) {
					c.MustExec(t, "rm", "-rf", src+"/debs")
					c.MustExec(t, "mkdir", "-p", src+"/debs/dists")
					for _, s := range suites {
						c.MustExec(t, "mkdir", src+"/debs/dists/"+s)
					}
					r := c.Exec(t, "bash", catalog)
					assert.NotEqual(t, 0, r.Code, logs(r))
					assert.Contains(t, r.Stderr, src+"/debs/dists", logs(r))
					assert.Contains(t, r.Stderr, fmt.Sprintf("found %d", len(suites)), logs(r))
				})
			}
			c.MustExec(t, "rm", "-rf", src+"/debs")

			others := slices.DeleteFunc(slices.Clone(mainFixtures), func(pkg string) bool { return pkg == "spire-agent" })
			debs := buildDebs(t, c, slices.Concat(others, packages(one), l.ovn)...)
			publish(t, c, path.Dir(debs["nvke-agent"]), one)

			r := c.Exec(t, "bash", script(t, c, "nvke-build-source.sh", provisionPrelude, catalogBlock, buildBlock))
			assert.NotEqual(t, 0, r.Code, logs(r))
			assert.Contains(t, r.Stderr, "spire-agent", logs(r))
			assertNoHTTPServer(t, c)

			c.MustExec(t, "sh", "-c", "rm -rf /var/lib/apt/lists/*")
			c.MustExec(t, catalogUpdate...)
			// Valid only with one provider: apt refuses a virtual name that
			// several packages provide.
			c.MustExec(t, "env", "DEBIAN_FRONTEND=noninteractive", "apt-get", "install", "-y", "nvke-kubeadm-distro")
			pkg := one[0].pkg
			assert.Equal(t, "install ok installed", c.MustExec(t, "dpkg-query", "-W", "-f=${Status}", pkg), pkg)
			assert.Equal(t, fixtureContent(pkg), c.MustExec(t, "cat", fixtureFile(pkg)), "the file %s installs", pkg)
		})
	}
}

// TestUbuntuSources runs the block that removes the installer's Ubuntu sources
// (#2213): with the switch on, only the catalog's list is left; with it off,
// every source stays.
func TestUbuntuSources(t *testing.T) {
	rt := containertest.Runtime(t)
	t.Parallel()
	bin := containertest.Binary(t, nvkeOSPackage)
	sourcesBlock := block(t, hostProvision, "nvke-ubuntu-sources")

	for _, base := range containertest.Bases {
		t.Run(containertest.BaseName(base), func(t *testing.T) {
			t.Parallel()
			c := start(t, rt, base, bin)
			for _, tc := range []struct {
				name, fromSuite string
				want            string
			}{
				{"switch on keeps only the catalog", "1", "nke-local.list\n"},
				{"switch off keeps every source", "0", "nke-local.list\nubuntu.sources\nubuntu.sources.curtin.orig\n"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					c.MustExec(t, "sh", "-c", `mkdir -p /etc/apt/sources.list.d &&
  echo '# Ubuntu sources' >/etc/apt/sources.list &&
  rm -f /etc/apt/sources.list.d/* &&
  for f in nke-local.list ubuntu.sources ubuntu.sources.curtin.orig; do echo x >/etc/apt/sources.list.d/$f; done`)
					c.MustExec(t, "bash", script(t, c, "nvke-ubuntu-sources.sh", provisionPrelude, "INSTALL_FROM_SUITE="+tc.fromSuite+"\n", sourcesBlock))
					got := c.MustExec(t, "sh", "-c", "ls -A /etc/apt/sources.list.d | sort")
					assert.Equal(t, strings.TrimSpace(tc.want), strings.TrimSpace(got), tc.name)
					exists := c.Exec(t, "test", "-e", "/etc/apt/sources.list")
					assert.Equal(t, tc.fromSuite == "0", exists.Code == 0, "/etc/apt/sources.list exists after the block")
				})
			}
		})
	}
}

// TestCalicoAbsenceCheck proves the boot check detects installed packages,
// catalog entries and renamed cached debs, rather than only an empty fixture.
func TestCalicoAbsenceCheck(t *testing.T) {
	rt := containertest.Runtime(t)
	t.Parallel()
	bin := containertest.Binary(t, nvkeOSPackage)
	l := lockedPackages(t, runtime.GOARCH)
	for _, base := range containertest.Bases {
		t.Run(containertest.BaseName(base), func(t *testing.T) {
			t.Parallel()
			c := start(t, rt, base, bin)
			one := l.streams[:1]
			debs := buildDebs(t, c, slices.Concat(mainFixtures, packages(one), l.ovn)...)
			publish(t, c, path.Dir(debs["nvke-agent"]), one)
			c.MustExec(t, "bash", script(t, c, "provisioning.sh", provisionPrelude,
				block(t, hostProvision, "nvke-catalog"), block(t, hostProvision, "nvke-build-source"),
				block(t, hostProvision, "nvke-build-source-cleanup")))
			c.MustExec(t, catalogUpdate...)
			check := script(t, c, "calico-absence.sh", "set -euo pipefail\nsudo() { \"$@\"; }\n", block(t, hostBootSmoke, "calico-absence-check"))
			c.MustExec(t, "bash", check)
			pkg := "nvke-cni-calico-manifests-3.30.1"
			deb := buildDebs(t, c, pkg)[pkg]
			for _, dir := range []string{"/usr/lib/nvke/debs/pool", "/var/tmp/nke-image/debs/pool", "/var/cache/apt/archives"} {
				c.MustExec(t, "mkdir", "-p", dir)
				c.MustExec(t, "cp", deb, dir+"/innocent.deb")
				r := c.Exec(t, "bash", check)
				assert.NotEqual(t, 0, r.Code, logs(r))
				assert.Contains(t, r.Stderr, "cached Calico package "+dir+"/innocent.deb")
				c.MustExec(t, "rm", dir+"/innocent.deb")
			}
			for _, payload := range []string{"/usr/share/nvke-cni/calico", "/usr/lib/nvke/cni-calico"} {
				c.MustExec(t, "mkdir", "-p", payload)
				c.MustExec(t, "touch", payload+"/leftover.tar")
				r := c.Exec(t, "bash", check)
				assert.NotEqual(t, 0, r.Code, logs(r))
				assert.Contains(t, r.Stderr, "Calico payload remains at "+payload)
				c.MustExec(t, "rm", "-rf", payload)
			}
			c.MustExec(t, "dpkg", "-i", deb)
			r := c.Exec(t, "bash", check)
			assert.NotEqual(t, 0, r.Code, logs(r))
			assert.Contains(t, r.Stderr, "a Calico package is installed")
			c.MustExec(t, "dpkg", "--purge", pkg)
			// A legacy signed suite makes Calico available without installing
			// it or adding it to the image's cached pool. This isolates apt's
			// catalog check from the installed-package and cached-deb checks.
			c.CopyIn(t, filepath.Join(hostPackages, "cni-calico", "lock"), path.Join(ctrPackages, "cni-calico", "lock"))
			buildDebs(t, c, "nvke-cni-calico-images-3.30.1")
			legacy := ctrDir + "/legacy"
			c.MustExec(t, ctrNVKEOS, "publish", "--debs", path.Dir(deb), "--out", legacy,
				"--version", imageVersion, "--arch", runtime.GOARCH, "--packages-dir", ctrPackages,
				"--k8s-versions", one[0].lock)
			source := script(t, c, "legacy.list", "deb [signed-by="+legacy+"/nvke-archive-keyring.gpg] file:"+legacy+" "+suite+" main kubernetes\n")
			c.MustExec(t, "cp", source, "/etc/apt/sources.list.d/nke-local.list")
			c.MustExec(t, catalogUpdate...)

			r = c.Exec(t, "bash", check)
			assert.NotEqual(t, 0, r.Code, logs(r))
			assert.Contains(t, r.Stderr, "the local catalog offers Calico")
		})
	}
}

// TestProvisioningIgnoresLegacyCalicoMain proves removing the manifests install
// block matters even when an older caller supplies a suite that offers Calico.
// Normal image publication rejects this input before provisioning.
func TestProvisioningIgnoresLegacyCalicoMain(t *testing.T) {
	rt := containertest.Runtime(t)
	t.Parallel()
	bin := containertest.Binary(t, nvkeOSPackage)
	arch := runtime.GOARCH
	l := lockedPackages(t, arch)
	for _, base := range containertest.Bases {
		t.Run(containertest.BaseName(base), func(t *testing.T) {
			t.Parallel()
			c := start(t, rt, base, bin)
			c.CopyIn(t, filepath.Join(hostPackages, "cni-calico", "lock"), path.Join(ctrPackages, "cni-calico", "lock"))
			one := l.streams[:1]
			calico := []string{"nvke-cni-calico-manifests-3.30.1", "nvke-cni-calico-images-3.30.1"}
			debs := buildDebs(t, c, slices.Concat(mainFixtures, packages(one), l.ovn, calico)...)
			c.MustExec(t, "mkdir", "-p", src)
			c.MustExec(t, ctrNVKEOS, "publish", "--debs", path.Dir(debs["nvke-agent"]), "--out", src+"/debs",
				"--version", imageVersion, "--arch", arch, "--packages-dir", ctrPackages, "--k8s-versions", one[0].lock)
			c.MustExec(t, "bash", script(t, c, "provisioning.sh", provisionPrelude,
				block(t, hostProvision, "nvke-catalog"), block(t, hostProvision, "nvke-build-source"),
				block(t, hostProvision, "nvke-build-source-cleanup")))
			installed := c.MustExec(t, "dpkg-query", "-W", "-f=${Package} ${Status}\n")
			assert.NotContains(t, installed, "nvke-cni-calico")
		})
	}
}

// TestCalicoAbsencePermissions exercises the production privilege boundary.
// Unsudoed filesystem tools really run as nobody, while the sudo test function
// dispatches the root tool directly, as the privileged container harness does.
func TestCalicoAbsencePermissions(t *testing.T) {
	rt := containertest.Runtime(t)
	t.Parallel()
	bin := containertest.Binary(t, nvkeOSPackage)
	l := lockedPackages(t, runtime.GOARCH)
	for _, base := range containertest.Bases {
		t.Run(containertest.BaseName(base), func(t *testing.T) {
			t.Parallel()
			c := start(t, rt, base, bin)
			one := l.streams[:1]
			debs := buildDebs(t, c, slices.Concat(mainFixtures, packages(one), l.ovn)...)
			publish(t, c, path.Dir(debs["nvke-agent"]), one)
			c.MustExec(t, "bash", script(t, c, "provisioning.sh", provisionPrelude,
				block(t, hostProvision, "nvke-catalog"), block(t, hostProvision, "nvke-build-source"),
				block(t, hostProvision, "nvke-build-source-cleanup")))
			c.MustExec(t, catalogUpdate...)
			protected := "/var/cache/apt/archives/partial"
			c.MustExec(t, "mkdir", "-p", protected)
			c.MustExec(t, "chmod", "0700", protected)
			c.MustExec(t, "cp", debs["spire-agent"], protected+"/innocent.deb")
			c.MustExec(t, "chmod", "0600", protected+"/innocent.deb")
			// A sibling private directory is not the provisioning payload.
			c.MustExec(t, "mkdir", "-p", "/var/tmp/systemd-private-fixture")
			c.MustExec(t, "chmod", "0700", "/var/tmp/systemd-private-fixture")
			prelude := `set -euo pipefail
find() { runuser -u nobody -- find "$@"; }
dpkg-deb() { runuser -u nobody -- dpkg-deb "$@"; }
sudo() { command "$@"; }
`
			production := block(t, hostBootSmoke, "calico-absence-check")
			check := script(t, c, "calico-permissions.sh", prelude, production)
			c.MustExec(t, "bash", check)
			// Detect either lost privilege boundary, rather than merely
			// proving a root-only test shell can inspect the fixture.
			for _, tool := range []string{"find", "dpkg-deb"} {
				broken := strings.ReplaceAll(production, "sudo "+tool, tool)
				r := c.Exec(t, "bash", script(t, c, "calico-unprivileged-"+tool+".sh", prelude, broken))
				assert.NotEqual(t, 0, r.Code, logs(r))
				assert.Contains(t, r.Stderr, "Permission denied")
			}
			pkg := "nvke-cni-calico-images-3.30.1"
			deb := buildDebs(t, c, pkg)[pkg]
			c.MustExec(t, "cp", deb, protected+"/innocent.deb")
			r := c.Exec(t, "bash", check)
			assert.NotEqual(t, 0, r.Code, logs(r))
			assert.Contains(t, r.Stderr, "cached Calico package "+protected+"/innocent.deb")
		})
	}
}
