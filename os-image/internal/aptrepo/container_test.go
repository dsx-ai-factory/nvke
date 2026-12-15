// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package aptrepo_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo"
	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo/aptrepotest"
	"github.com/dsx-ai-factory/nvke/os-image/internal/containertest"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

// innerEnv marks a run of this package's test binary inside a container. It
// is internal, not a switch for users: only TestContainers sets it, on the
// binary it runs in each container, so NVKE_OS_CONTAINER_RUNTIME stays the one
// switch of the container tier. The TestInner tests skip without it.
const innerEnv = "NVKE_OS_CONTAINER_INNER"

// innerTests are the tests TestContainers requires to pass in every container.
var innerTests = []string{
	"TestInnerEngineRules",
	"TestInnerRefusedDeb",
	"TestInnerPublishFiles",
	"TestInnerFailingSigner",
	"TestInnerGPGSignatures",
	"TestInnerGPGPublicKey",
	"TestInnerDatesFromClock",
	"TestInnerGPGClose",
	"TestInnerGPGKeyGenerationFails",
}

const (
	thisPackage = "github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo"
	// innerTimeout bounds one run of the inner tests.
	innerTimeout = 4 * time.Minute
)

// TestContainers runs the TestInner tests in a container of every base, where
// Reprepro and GPG drive the real reprepro and gpg.
func TestContainers(t *testing.T) {
	rt := containertest.Runtime(t)
	t.Parallel()
	bin := containertest.TestBinary(t, thisPackage)
	for _, base := range containertest.Bases {
		t.Run(base[strings.LastIndex(base, "/")+1:], func(t *testing.T) {
			t.Parallel()
			c := containertest.Start(t, rt, containertest.ToolImage(t, rt, base))
			c.CopyIn(t, bin, "/usr/local/bin/aptrepo.test")

			r := c.Exec(t, "env", innerEnv+"=1", "/usr/local/bin/aptrepo.test",
				"-test.run", "^TestInner", "-test.v", "-test.count=1", "-test.timeout="+innerTimeout.String())

			passed := map[string]bool{}
			for _, line := range strings.Split(r.Stdout, "\n") {
				if rest, ok := strings.CutPrefix(line, "--- PASS: "); ok {
					passed[strings.Fields(rest + " ")[0]] = true
				}
			}
			var notPassed []string
			for _, name := range innerTests {
				if !passed[name] {
					notPassed = append(notPassed, name)
				}
			}
			if r.Code != 0 || len(notPassed) > 0 || strings.Contains(r.Stdout, "--- SKIP: ") {
				t.Fatalf("inner tests: exit %d, not passed: %v\nstdout:\n%s\nstderr:\n%s", r.Code, notPassed, r.Stdout, r.Stderr)
			}
		})
	}
}

// inner skips the test outside TestContainers' run.
func inner(t *testing.T) {
	t.Helper()
	if os.Getenv(innerEnv) != "1" {
		t.Skip("runs only inside a container, started by TestContainers")
	}
}

// newReprepro returns a Reprepro for suite on a new root, closed when the test
// ends, and the root.
func newReprepro(t *testing.T, run runner.Runner, suite aptrepo.Suite) (*aptrepo.Reprepro, string) {
	t.Helper()
	root := t.TempDir()
	r, err := aptrepo.NewReprepro(run, root, suite)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, r.Close()) })
	return r, root
}

// newGPG returns a GPG closed when the test ends.
func newGPG(t *testing.T, run runner.Runner) *aptrepo.GPG {
	t.Helper()
	g, err := aptrepo.NewGPG(t.Context(), run)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, g.Close()) })
	return g
}

// buildDeb builds a deb with dpkg-deb, its control file holding the given
// fields, a Maintainer and a Description, and Section and Priority only when
// section is set.
func buildDeb(t *testing.T, pkg, version, arch string, section bool) aptrepo.Deb {
	t.Helper()
	stage := t.TempDir()
	control := fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: nvke-test fixtures <nvke-test@example.com>\n",
		pkg, version, arch)
	if section {
		control += "Section: admin\nPriority: optional\n"
	}
	control += "Description: nvke test fixture " + pkg + "\n"
	debian := filepath.Join(stage, "DEBIAN")
	require.NoError(t, os.Mkdir(debian, 0o755))
	require.NoError(t, os.Chmod(debian, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(debian, "control"), []byte(control), 0o644))
	out := filepath.Join(t.TempDir(), pkg+"_"+version+"_"+arch+".deb")
	_, err := runner.Exec{}.Run(t.Context(), runner.Cmd{Name: "dpkg-deb", Args: []string{"--root-owner-group", "--build", stage, out}})
	require.NoError(t, err)
	return aptrepo.Deb{Path: out, Package: pkg, Version: version, Architecture: arch}
}

// listPackages returns, per component, the debs that suite's Packages indexes
// under root list, across architectures, once each, as
// package_version_architecture. Every index must exist.
func listPackages(t *testing.T, root string, suite aptrepo.Suite) map[string][]string {
	t.Helper()
	listed := map[string][]string{}
	for _, c := range suite.Components {
		for _, a := range suite.Architectures {
			index, err := os.ReadFile(filepath.Join(root, "dists", suite.Codename, c, "binary-"+a, "Packages"))
			require.NoError(t, err)
			for _, stanza := range strings.Split(string(index), "\n\n") {
				f := releaseFields([]byte(stanza))
				if f["Package"] == "" {
					continue
				}
				entry := f["Package"] + "_" + f["Version"] + "_" + f["Architecture"]
				if !slices.Contains(listed[c], entry) {
					listed[c] = append(listed[c], entry)
				}
			}
		}
	}
	return listed
}

// poolFiles returns the files under root/pool as slash paths relative to the
// pool.
func poolFiles(t *testing.T, root string) []string {
	t.Helper()
	pool := filepath.Join(root, "pool")
	if _, err := os.Stat(pool); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	var files []string
	require.NoError(t, filepath.WalkDir(pool, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(pool, p)
		files = append(files, filepath.ToSlash(rel))
		return err
	}))
	return files
}

// releaseFields returns the fields of a Release file or of one Packages
// stanza, leaving out the lines that continue a field.
func releaseFields(release []byte) map[string]string {
	fields := map[string]string{}
	for _, line := range strings.Split(string(release), "\n") {
		if k, v, ok := strings.Cut(line, ": "); ok && !strings.HasPrefix(line, " ") {
			fields[k] = v
		}
	}
	return fields
}

// gpgDir returns a new directory holding data as the file "data" and an empty
// GNUPGHOME "home", so that no check touches /root/.gnupg.
func gpgDir(t *testing.T, data []byte) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "data"), data, 0o644))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "home"), 0o700))
	return dir
}

// listPackets returns gpg --list-packets of data.
func listPackets(t *testing.T, data []byte) string {
	t.Helper()
	dir := gpgDir(t, data)
	out, err := runner.Exec{}.Run(t.Context(), runner.Cmd{
		Name: "gpg",
		Args: []string{"--homedir", filepath.Join(dir, "home"), "--batch", "--list-packets", filepath.Join(dir, "data")},
	})
	require.NoError(t, err)
	return string(out)
}

// gpgv verifies files with gpgv against key alone.
func gpgv(t *testing.T, key []byte, files ...string) error {
	t.Helper()
	dir := gpgDir(t, key)
	_, err := runner.Exec{}.Run(t.Context(), runner.Cmd{
		Name: "gpgv",
		Args: append([]string{"--homedir", filepath.Join(dir, "home"), "--keyring", filepath.Join(dir, "data")}, files...),
	})
	return err
}

var keyCreated = regexp.MustCompile(`:public key packet:\n\tversion 4, algo 22, created (\d+), expires 0\n`)

// processesNaming returns the command lines, from /proc, that contain s.
func processesNaming(s string) []string {
	cmdlines, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	var found []string
	for _, p := range cmdlines {
		b, err := os.ReadFile(p)
		if err != nil {
			continue // the process has ended
		}
		if cmd := strings.ReplaceAll(string(b), "\x00", " "); strings.Contains(cmd, s) {
			found = append(found, p+": "+cmd)
		}
	}
	return found
}

func TestInnerEngineRules(t *testing.T) {
	inner(t)
	roots := map[aptrepo.Engine]string{}
	runEngineRules(t,
		func(t *testing.T, suite aptrepo.Suite) aptrepo.Engine {
			r, root := newReprepro(t, runner.Exec{}, suite)
			roots[r] = root
			return r
		},
		func(t *testing.T, pkg, version, arch string) aptrepo.Deb {
			return buildDeb(t, pkg, version, arch, true)
		},
		func(t *testing.T, e aptrepo.Engine) map[string][]string { return listPackages(t, roots[e], ruleSuite) },
	)
}

func TestInnerRefusedDeb(t *testing.T) {
	inner(t)
	ctx := t.Context()
	r, root := newReprepro(t, runner.Exec{}, ruleSuite)
	// earlier is the same package as valid, for the other architecture: taking
	// valid out again must leave it.
	earlier := buildDeb(t, "nvke-test-agent", "1.0", "arm64", true)
	valid := buildDeb(t, "nvke-test-agent", "1.0", "amd64", true)
	validAll := buildDeb(t, "nvke-test-scripts", "1.0", "all", true)
	noSection := buildDeb(t, "nvke-test-nosection", "1.0", "amd64", false)
	require.NoError(t, r.Add(ctx, "main", earlier))

	err := r.Add(ctx, "main", valid, validAll, noSection)

	require.ErrorIs(t, err, aptrepo.ErrInvalidInput)
	assert.Contains(t, err.Error(), noSection.Path)
	assert.Contains(t, strings.ToLower(err.Error()), "section", "quotes reprepro")
	require.NoError(t, r.Publish(ctx, &aptrepotest.Signer{}))
	assert.Equal(t, map[string][]string{"main": {"nvke-test-agent_1.0_arm64"}}, listPackages(t, root, ruleSuite),
		"the indexes list only the earlier Add's deb")
	var pooled []string
	for _, f := range poolFiles(t, root) {
		pooled = append(pooled, path.Base(f))
	}
	assert.Equal(t, []string{filepath.Base(earlier.Path)}, pooled, "the pool holds only the earlier Add's deb")
}

func TestInnerPublishFiles(t *testing.T) {
	inner(t)
	ctx := t.Context()
	suite := aptrepo.Suite{
		Codename:      "nvke-test",
		Architectures: []string{"amd64", "arm64"},
		Components:    []string{"main", "kubernetes", "nvke-test-empty"},
	}
	r, root := newReprepro(t, runner.Exec{}, suite)
	agent := buildDeb(t, "nvke-test-agent", "1.0", "amd64", true)
	require.NoError(t, r.Add(ctx, "main", agent))
	require.NoError(t, r.Add(ctx, "kubernetes", agent))
	signer := &aptrepotest.Signer{}

	require.NoError(t, r.Publish(ctx, signer))

	des, err := os.ReadDir(root)
	require.NoError(t, err)
	var top []string
	for _, de := range des {
		top = append(top, de.Name())
	}
	assert.Equal(t, []string{"dists", "pool"}, top)

	dist := filepath.Join(root, "dists", "nvke-test")
	release, err := os.ReadFile(filepath.Join(dist, "Release"))
	require.NoError(t, err)
	require.Len(t, signer.Signed, 1)
	assert.Equal(t, string(release), string(signer.Signed[0]), "Sign got the Release file's bytes")
	wantIn, wantGPG, err := (&aptrepotest.Signer{}).Sign(ctx, release)
	require.NoError(t, err)
	for name, want := range map[string][]byte{"InRelease": wantIn, "Release.gpg": wantGPG} {
		got, err := os.ReadFile(filepath.Join(dist, name))
		require.NoError(t, err)
		assert.Equal(t, string(want), string(got), name)
		info, err := os.Stat(filepath.Join(dist, name))
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o644), info.Mode().Perm(), name)
	}

	fields := releaseFields(release)
	assert.Equal(t, "nvke-test", fields["Codename"])
	assert.Equal(t, "amd64 arm64", fields["Architectures"])
	assert.Equal(t, "main kubernetes nvke-test-empty", fields["Components"])
	assert.NotContains(t, fields, "Valid-Until")

	assert.Equal(t, map[string][]string{"main": {"nvke-test-agent_1.0_amd64"}, "kubernetes": {"nvke-test-agent_1.0_amd64"}},
		listPackages(t, root, suite))
	for _, a := range suite.Architectures {
		index, err := os.ReadFile(filepath.Join(dist, "nvke-test-empty", "binary-"+a, "Packages"))
		require.NoError(t, err)
		assert.Empty(t, index, "nvke-test-empty %s", a)
	}

	deb, err := os.ReadFile(agent.Path)
	require.NoError(t, err)
	files := poolFiles(t, root)
	for _, c := range []string{"main", "kubernetes"} {
		var inComponent []string
		for _, f := range files {
			if strings.HasPrefix(f, c+"/") {
				inComponent = append(inComponent, f)
			}
		}
		require.Len(t, inComponent, 1, "pool/%s: %v", c, files)
		assert.Equal(t, "nvke-test-agent_1.0_amd64.deb", filepath.Base(inComponent[0]))
		pooled, err := os.ReadFile(filepath.Join(root, "pool", filepath.FromSlash(inComponent[0])))
		require.NoError(t, err)
		assert.True(t, bytes.Equal(deb, pooled), "pool/%s holds the deb", inComponent[0])
	}
}

func TestInnerFailingSigner(t *testing.T) {
	inner(t)
	ctx := t.Context()
	r, root := newReprepro(t, runner.Exec{}, ruleSuite)
	require.NoError(t, r.Add(ctx, "main", buildDeb(t, "nvke-test-agent", "1.0", "amd64", true)))
	signErr := errors.New("nvke-test signer refused")

	err := r.Publish(ctx, &aptrepotest.Signer{SignErr: signErr})

	require.ErrorIs(t, err, signErr)
	assert.NotErrorIs(t, err, aptrepo.ErrInvalidInput)
	dist := filepath.Join(root, "dists", ruleSuite.Codename)
	assert.FileExists(t, filepath.Join(dist, "Release"))
	assert.NoFileExists(t, filepath.Join(dist, "InRelease"))
	assert.NoFileExists(t, filepath.Join(dist, "Release.gpg"))
}

func TestInnerGPGSignatures(t *testing.T) {
	inner(t)
	ctx := t.Context()
	g := newGPG(t, runner.Exec{})
	// A gpg.conf asking for SHA-256 stands in for a gpg whose default digest
	// is not SHA-512, as gpg 2.4's is.
	require.NoError(t, os.WriteFile(filepath.Join(aptrepo.GPGHome(g), "gpg.conf"), []byte("digest-algo SHA256\n"), 0o600))
	r, root := newReprepro(t, runner.Exec{}, ruleSuite)
	require.NoError(t, r.Add(ctx, "main", buildDeb(t, "nvke-test-agent", "1.0", "amd64", true)))
	require.NoError(t, r.Publish(ctx, g))
	key, err := g.PublicKey(ctx)
	require.NoError(t, err)
	otherKey, err := newGPG(t, runner.Exec{}).PublicKey(ctx)
	require.NoError(t, err)

	dist := filepath.Join(root, "dists", ruleSuite.Codename)
	release, inRelease, releaseGPG := filepath.Join(dist, "Release"), filepath.Join(dist, "InRelease"), filepath.Join(dist, "Release.gpg")
	assert.NoError(t, gpgv(t, key, inRelease), "InRelease")
	assert.NoError(t, gpgv(t, key, releaseGPG, release), "Release.gpg over Release")
	assert.Error(t, gpgv(t, otherKey, inRelease), "InRelease against another key")
	assert.Error(t, gpgv(t, otherKey, releaseGPG, release), "Release.gpg against another key")

	in, err := os.ReadFile(inRelease)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(in), "-----BEGIN PGP SIGNED MESSAGE-----\nHash: SHA512\n\n"), "InRelease:\n%s", in)
	assert.Contains(t, string(in), "\nCodename: nvke-test\n")
	detached, err := os.ReadFile(releaseGPG)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(detached), "-----BEGIN PGP SIGNATURE-----\n"), "Release.gpg:\n%s", detached)
	assert.Regexp(t, `(?m)^\tdigest algo 10,`, listPackets(t, detached), "Release.gpg over SHA-512")
}

func TestInnerGPGPublicKey(t *testing.T) {
	inner(t)
	key, err := newGPG(t, runner.Exec{}).PublicKey(t.Context())
	require.NoError(t, err)

	assert.False(t, bytes.HasPrefix(key, []byte("-----BEGIN")), "not armored")
	packets := listPackets(t, key)
	assert.Equal(t, 1, strings.Count(packets, ":public key packet:"), packets)
	assert.NotContains(t, packets, "secret key packet")
	assert.Regexp(t, keyCreated, packets, "one version 4 EdDSA key")
	assert.Contains(t, packets, "ed25519")
	assert.NotContains(t, packets, "key expires after", "no expiry")
	uid := regexp.MustCompile(`:user ID packet: "([^"]*)"`).FindStringSubmatch(packets)
	require.NotNil(t, uid, packets)
	assert.Contains(t, uid[1], "nvke")
	assert.NotContains(t, uid[1], "@", "no e-mail address")
}

func TestInnerDatesFromClock(t *testing.T) {
	inner(t)
	const decoyHome = "/tmp/nvke-test-decoy-gnupghome"
	t.Setenv("SOURCE_DATE_EPOCH", "315532800")
	t.Setenv("GNUPGHOME", decoyHome)
	ctx := t.Context()
	var cmds []runner.Cmd
	record := runner.Func(func(ctx context.Context, c runner.Cmd) ([]byte, error) {
		cmds = append(cmds, c)
		return runner.Exec{}.Run(ctx, c)
	})
	g := newGPG(t, record)
	r, root := newReprepro(t, record, ruleSuite)
	require.NoError(t, r.Add(ctx, "main", buildDeb(t, "nvke-test-agent", "1.0", "amd64", true)))
	require.NoError(t, r.Publish(ctx, g))
	key, err := g.PublicKey(ctx)
	require.NoError(t, err)
	now := time.Now()

	release, err := os.ReadFile(filepath.Join(root, "dists", ruleSuite.Codename, "Release"))
	require.NoError(t, err)
	date, err := time.Parse(time.RFC1123, releaseFields(release)["Date"])
	require.NoError(t, err)
	assert.WithinDuration(t, now, date, 24*time.Hour, "the Release file's Date")
	created := keyCreated.FindStringSubmatch(listPackets(t, key))
	require.NotNil(t, created)
	epoch, err := strconv.ParseInt(created[1], 10, 64)
	require.NoError(t, err)
	assert.WithinDuration(t, now, time.Unix(epoch, 0), 24*time.Hour, "the key's creation time")

	require.NotEmpty(t, cmds)
	for _, c := range cmds {
		require.NotNil(t, c.Env, "%s %q", c.Name, c.Args)
		var homes []string
		for _, kv := range c.Env {
			assert.False(t, strings.HasPrefix(kv, "SOURCE_DATE_EPOCH="), "%s %q: %s", c.Name, c.Args, kv)
			if home, ok := strings.CutPrefix(kv, "GNUPGHOME="); ok {
				homes = append(homes, home)
			}
		}
		if c.Name == "gpg" {
			assert.Equal(t, []string{aptrepo.GPGHome(g)}, homes, "gpg %q", c.Args)
		}
	}
	assert.NoDirExists(t, decoyHome)
}

func TestInnerGPGClose(t *testing.T) {
	inner(t)
	ctx := t.Context()
	g, err := aptrepo.NewGPG(ctx, runner.Exec{})
	require.NoError(t, err)
	home := aptrepo.GPGHome(g)
	info, err := os.Stat(home)
	require.NoError(t, err)
	assert.True(t, info.IsDir())
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())
	assert.Equal(t, "/tmp", filepath.Dir(home))
	assert.True(t, strings.HasPrefix(filepath.Base(home), "nvke-gpg-"), home)
	// gpg-agent 2.4 exits by itself once its socket is removed with the home.
	// Restarted with disable-check-own-socket, it stands in for an agent that
	// outlives its home, so only Close can stop it.
	require.NoError(t, os.WriteFile(filepath.Join(home, "gpg-agent.conf"), []byte("disable-check-own-socket\n"), 0o600))
	_, err = runner.Exec{}.Run(ctx, runner.Cmd{Name: "gpgconf", Args: []string{"--kill", "gpg-agent"}, Env: append(os.Environ(), "GNUPGHOME="+home)})
	require.NoError(t, err)
	_, _, err = g.Sign(ctx, []byte("Codename: nvke-test\n"))
	require.NoError(t, err)
	require.NotEmpty(t, processesNaming(home), "gpg-agent runs for the home")

	require.NoError(t, g.Close())

	assert.NoDirExists(t, home)
	// gpgconf --kill waits only for gpg-connect-agent, which ends once the
	// agent has answered KILLAGENT and closed the connection. The agent exits
	// after that (GnuPG's agent/command.c), so Close can return first.
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Empty(c, processesNaming(home), "gpg-agent has stopped")
	}, 5*time.Second, 50*time.Millisecond)
	assert.NoError(t, g.Close(), "a second Close")
	_, _, err = g.Sign(ctx, []byte("Codename: nvke-test\n"))
	assert.Error(t, err, "Sign after Close")
	_, err = g.PublicKey(ctx)
	assert.Error(t, err, "PublicKey after Close")
	assert.NoDirExists(t, home, "nothing makes the home again")
	assert.NoDirExists(t, "/root/.gnupg")
}

func TestInnerGPGKeyGenerationFails(t *testing.T) {
	inner(t)
	homes := func() []string {
		m, err := filepath.Glob("/tmp/nvke-gpg-*")
		require.NoError(t, err)
		return m
	}
	before := homes()
	errKeygen := errors.New("nvke-test key generation refused")
	run := runner.Func(func(ctx context.Context, c runner.Cmd) ([]byte, error) {
		if slices.Contains(c.Args, "--quick-generate-key") {
			return nil, errKeygen
		}
		return runner.Exec{}.Run(ctx, c)
	})

	g, err := aptrepo.NewGPG(t.Context(), run)

	require.ErrorIs(t, err, errKeygen)
	assert.Nil(t, g)
	assert.Equal(t, before, homes(), "no GNUPGHOME is left behind")
}
