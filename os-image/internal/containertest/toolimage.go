// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package containertest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	goruntime "runtime"
	"strings"
	"syscall"
	"testing"
)

const (
	// toolRepo is the repository every tool image is tagged into.
	toolRepo = "localhost/nvke-os-test-tools"
	// toolRecipe versions the build below. Bump it whenever toolScript or the
	// way ToolImage runs it changes, so cached images built the old way are
	// not reused.
	toolRecipe = 1
	// toolBuildDir holds everything the build adds for apt's use only: the CA
	// bundle, the snapshot source and the package lists. The build removes it.
	toolBuildDir = "/tmp/nvke-test-tools-build"
	// snapshotVars is where the image build pins the Ubuntu snapshot,
	// relative to the os-image module root.
	snapshotVars = "packer/variables.pkr.hcl"
)

// toolScript installs the packages given after the archive URL from that
// archive alone, then removes every trace of the archive, the lists and the CA
// bundle. The series is the base's own; apt verifies with the base's archive
// keyring and its own verifier, unchanged. apt never downgrades without
// --allow-downgrades, which is not passed.
const toolScript = `set -eu
archive=$1
shift
w=` + toolBuildDir + `
. /etc/os-release
s=$VERSION_CODENAME
mkdir -p "$w/sources.list.d" "$w/lists"
cat >"$w/sources.list.d/nvke-snapshot.sources" <<EOF
Types: deb
URIs: $archive
Suites: $s $s-updates $s-security
Components: main universe
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg
EOF
o="-o Acquire::https::CaInfo=$w/ca.crt -o Dir::Etc::SourceList=/dev/null -o Dir::Etc::SourceParts=$w/sources.list.d -o Dir::State::Lists=$w/lists"
export DEBIAN_FRONTEND=noninteractive
apt-get $o update
apt-get $o install -y --no-install-recommends "$@"
apt-get $o clean
rm -rf "$w" /etc/apt/sources.list /etc/apt/sources.list.d/*
`

// caCandidates are the host CA bundles the build tries, in order, when
// SSL_CERT_FILE is not set: Debian and Ubuntu, Fedora and RHEL, macOS, and
// openSUSE.
var caCandidates = []string{
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/ssl/cert.pem",
	"/etc/ssl/ca-bundle.pem",
}

var snapshotID = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z$`)

// ToolImage returns the tag of an image made from base, for linux/GOARCH, with
// ToolPackages installed from the Ubuntu snapshot the image build pins in
// packer/variables.pkr.hcl, and with no apt source, package list or CA bundle
// left behind. The image is built once and reused by later calls, also from
// other test processes; concurrent first calls build it once.
func ToolImage(t testing.TB, runtime, base string) string {
	t.Helper()
	vars := filepath.Join(mustModuleRoot(t), snapshotVars)
	baseURL, id, err := readSnapshot(vars)
	if err != nil {
		t.Fatal(err)
	}
	tag := toolTag(toolInputs{
		Base:        base,
		SnapshotURL: baseURL,
		SnapshotID:  id,
		Packages:    ToolPackages,
		GOARCH:      goruntime.GOARCH,
		Recipe:      toolRecipe,
	})
	lockedImage(t, runtime, tag, func() {
		buildToolImage(t, runtime, base, baseURL+"/"+id, tag)
	})
	return tag
}

func buildToolImage(t testing.TB, rt, base, archive, tag string) {
	t.Helper()
	ca, err := caBundle(caCandidates)
	if err != nil {
		t.Fatal(err)
	}
	caCopy, err := readableCopy(ca, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("building %s from %s with %s from %s", tag, base, ToolPackages, archive)
	pullMissing(t, rt, base)
	c := startContainer(t, rt, base)
	defer c.remove(t)
	c.CopyIn(t, caCopy, toolBuildDir+"/ca.crt")
	c.MustExec(t, append([]string{"sh", "-c", toolScript, "sh", archive}, ToolPackages...)...)
	runtimeCmd(t, rt, "commit", c.name, tag)
}

// toolInputs is everything a tool image's tag depends on.
type toolInputs struct {
	Base        string
	SnapshotURL string
	SnapshotID  string
	Packages    []string
	GOARCH      string
	Recipe      int
}

// toolTag is the tool image tag for in: the repository and the first 16 hex
// digits of a SHA-256 over every input.
func toolTag(in toolInputs) string {
	// Marshalling a struct of strings and ints cannot fail, and JSON keeps the
	// fields apart, so no two inputs hash the same bytes.
	b, _ := json.Marshal(in)
	sum := sha256.Sum256(b)
	return toolRepo + ":" + hex.EncodeToString(sum[:])[:16]
}

// readSnapshot returns the defaults of ubuntu_snapshot_base_url and
// ubuntu_snapshot in the Packer variables file at path.
func readSnapshot(path string) (baseURL, id string, err error) {
	src, err := os.ReadFile(path)
	if err != nil {
		return "", "", fmt.Errorf("reading the Ubuntu snapshot pin: %w", err)
	}
	if baseURL, err = hclDefault(src, "ubuntu_snapshot_base_url"); err != nil {
		return "", "", fmt.Errorf("%s: %w", path, err)
	}
	if !strings.HasPrefix(baseURL, "https://") && !strings.HasPrefix(baseURL, "http://") {
		return "", "", fmt.Errorf("%s: ubuntu_snapshot_base_url default %q is not an http(s) URL", path, baseURL)
	}
	if id, err = hclDefault(src, "ubuntu_snapshot"); err != nil {
		return "", "", fmt.Errorf("%s: %w", path, err)
	}
	if !snapshotID.MatchString(id) {
		return "", "", fmt.Errorf("%s: ubuntu_snapshot default %q is not a snapshot ID (YYYYMMDDTHHMMSSZ)", path, id)
	}
	return strings.TrimSuffix(baseURL, "/"), id, nil
}

var hclStringDefault = regexp.MustCompile(`(?m)^\s*default\s*=\s*"([^"]*)"\s*$`)

// hclDefault returns the string default of the top-level variable name. A
// variable block ends at the first closing brace in column one.
func hclDefault(src []byte, name string) (string, error) {
	block := regexp.MustCompile(`(?ms)^variable\s+"` + regexp.QuoteMeta(name) + `"\s*\{(.*?)^\}`).FindSubmatch(src)
	if block == nil {
		return "", fmt.Errorf("no variable %q", name)
	}
	def := hclStringDefault.FindSubmatch(block[1])
	if def == nil {
		return "", fmt.Errorf("variable %q has no string default", name)
	}
	return string(def[1]), nil
}

// caBundle returns SSL_CERT_FILE when it is set, else the first of candidates
// that exists.
func caBundle(candidates []string) (string, error) {
	if f := os.Getenv("SSL_CERT_FILE"); f != "" {
		return f, nil
	}
	for _, c := range candidates {
		if _, err := os.Stat(c); err == nil {
			return c, nil
		}
	}
	return "", fmt.Errorf("no CA bundle for the tool image build: SSL_CERT_FILE is not set and none of %s exists",
		strings.Join(candidates, ", "))
}

// readableCopy copies the CA bundle at src, read through any symlink, to
// dir/ca.crt and returns that path. The runtime gets a plain, world-readable
// file: apt fetches as the unprivileged _apt user.
func readableCopy(src, dir string) (string, error) {
	pem, err := os.ReadFile(src)
	if err != nil {
		return "", fmt.Errorf("reading the CA bundle: %w", err)
	}
	dst := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(dst, pem, 0o644); err != nil {
		return "", fmt.Errorf("copying the CA bundle: %w", err)
	}
	// WriteFile's mode passes through the umask, and 077 leaves 0600. Chmod's
	// does not.
	if err := os.Chmod(dst, 0o644); err != nil {
		return "", fmt.Errorf("making the CA bundle copy readable: %w", err)
	}
	return dst, nil
}

// lockedImage returns the ID of the image tagged tag, calling build first when
// there is none. An advisory lock under os.TempDir(), named by the tag, is held
// across the check and the build, so concurrent callers in this and other
// processes build once.
func lockedImage(t testing.TB, rt, tag string, build func()) string {
	t.Helper()
	unlock := lockFile(t, lockPath(tag))
	defer unlock()
	if id, ok := imageID(rt, tag); ok {
		return id
	}
	build()
	id, ok := imageID(rt, tag)
	if !ok {
		t.Fatalf("%s: the build finished but %s image inspect does not find it", tag, rt)
	}
	return id
}

func lockPath(tag string) string {
	return filepath.Join(os.TempDir(), "nvke-os-test-lock-"+strings.NewReplacer("/", "-", ":", "-").Replace(tag)+".lock")
}

// lockFile takes an exclusive flock on path, waiting for it, and returns the
// release. flock locks belong to the open file, so two goroutines of one
// process exclude each other as two processes do.
func lockFile(t testing.TB, path string) func() {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatalf("opening lock %s: %v", path, err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		_ = f.Close()
		t.Fatalf("locking %s: %v", path, err)
	}
	// Closing the file releases the lock.
	return func() { _ = f.Close() }
}

// imageID returns the ID of image and whether the runtime has it.
func imageID(rt, image string) (string, bool) {
	var stdout bytes.Buffer
	cmd := exec.Command(rt, "image", "inspect", "--format", "{{.Id}}", image)
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", false
	}
	return strings.TrimSpace(stdout.String()), true
}

// pullMissing pulls image for the container platform unless the runtime
// already has it, so a cached base is never replaced under its tool image.
func pullMissing(t testing.TB, rt, image string) {
	t.Helper()
	if _, ok := imageID(rt, image); !ok {
		runtimeCmd(t, rt, "pull", "--platform", platform, image)
	}
}
