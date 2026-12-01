// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imageprovenance

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
)

const (
	testIdentity    = `^https://github\.com/example/nvkr/\.github/workflows/nvkr-run-nvke\.yml@refs/heads/main$`
	testCosign      = "/opt/nvkr/bin/cosign"
	testCosignSHA   = "sha256:1234123412341234123412341234123412341234123412341234123412341234"
	testDockerCfg   = "/etc/nvkr/registry"
	testControllerS = "postgres://controller:REDACTED@db.example.test/nvke"
)

// authenticityFixture is nvkr's authenticity result for testRelease, with
// example values. Its amd64 disk is testSHA.
func authenticityFixture(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "release-authenticity.json"))
	require.NoError(t, err)
	return string(raw)
}

// fakeNVKR writes an nvkr stand-in that records its arguments and environment
// in the returned directory, then prints stdout and stderr and exits.
func fakeNVKR(t *testing.T, stdout, stderr string, exit int, hang bool) (string, string) {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "stdout")
	require.NoError(t, os.WriteFile(out, []byte(stdout), 0o600))
	script := "#!/bin/sh\n" +
		"printf '%s\\n' \"$@\" > '" + filepath.Join(dir, "args") + "'\n" +
		"env > '" + filepath.Join(dir, "env") + "'\n"
	if hang {
		script += "exec sleep 30\n"
	}
	script += "cat '" + out + "'\n" +
		"printf '%s\\n' '" + stderr + "' >&2\n" +
		"exit " + strconv.Itoa(exit) + "\n"
	binary := filepath.Join(dir, "nvkr")
	require.NoError(t, os.WriteFile(binary, []byte(script), 0o700))
	return binary, dir
}

func newTestCommand(t *testing.T, binary, dir string) *NVKRCommand {
	t.Helper()
	cmd, err := NewNVKRCommand(NVKRCommandConfig{
		Binary:         binary,
		CosignBinary:   testCosign,
		CosignDigest:   testCosignSHA,
		IdentityRegexp: testIdentity,
		Workspace:      filepath.Join(dir, "workspace"),
		DockerConfig:   testDockerCfg,
	})
	require.NoError(t, err)
	return cmd
}

func recorded(t *testing.T, dir, name string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, name))
	require.NoError(t, err)
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func flagValue(args []string, flag string) string {
	for i, arg := range args {
		if arg == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

func TestNVKRCommand_ReadsTheSignedDisks(t *testing.T) {
	t.Setenv("DB_CONNECTION_STRING", testControllerS)
	t.Setenv("DOCKER_CONFIG", "/home/controller/.docker")
	binary, dir := fakeNVKR(t, authenticityFixture(t), "", 0, false)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()

	release, err := newTestCommand(t, binary, dir).Authenticate(ctx, testRelease)
	require.NoError(t, err)
	assert.Equal(t, Release{Reference: testRelease, Disks: []Disk{
		{Name: "nvke-node-image-amd64", OS: "linux", Architecture: "amd64", Format: "qcow2", PayloadDigest: "sha256:" + testSHA},
		{Name: "nvke-node-fde-arm64", OS: "linux", Architecture: "arm64", Format: "qcow2", PayloadDigest: "sha256:" + strings.Repeat("ef", 32)},
	}}, release, "disks only; the oci artifact is not one")

	args := recorded(t, dir, "args")
	assert.Equal(t, []string{"release", "verify"}, args[:2])
	for flag, want := range map[string]string{
		"--reference":     testRelease,
		"--lane":          "pipeline-attested",
		"--scope":         "authenticity",
		"--identity":      "^(?:" + testIdentity + ")$",
		"--issuer":        DefaultNVKRIssuer,
		"--cosign":        testCosign,
		"--cosign-digest": testCosignSHA,
		"--ui":            "plain",
	} {
		assert.Equal(t, want, flagValue(args, flag), flag)
	}
	assert.NotContains(t, args, "--minimum-disk-evidence", "nvkr's default applies when unset")
	assert.NotContains(t, args, "--anonymous", "credentials are configured")
	timeout, err := time.ParseDuration(flagValue(args, "--timeout"))
	require.NoError(t, err)
	assert.Less(t, timeout, 10*time.Minute, "nvkr's own timeout falls inside the caller's deadline")
	workspace := flagValue(args, "--workspace")
	assert.Equal(t, filepath.Join(dir, "workspace", "runs"), workspace, "one root; nvkr removes each run's directory")
	assert.DirExists(t, workspace)

	env := recorded(t, dir, "env")
	assert.Contains(t, env, "DOCKER_CONFIG="+testDockerCfg, "registry credentials come from the configuration")
	assert.NotContains(t, env, "DOCKER_CONFIG=/home/controller/.docker", "not from the controller's environment")
	assert.Contains(t, env, "TMPDIR="+filepath.Join(dir, "workspace", "tmp"), "temporary files stay in the writable workspace")
	assert.Contains(t, env, "NVKR_METADATA_CACHE=off", "nvkr's metadata cache never evicts")
	assert.DirExists(t, filepath.Join(dir, "workspace", "tmp"))
	for _, line := range env {
		assert.NotContains(t, line, "DB_CONNECTION_STRING", "the controller's own settings stay out of nvkr's environment")
		assert.False(t, strings.HasPrefix(line, "TUF_ROOT="), "nvkr strips TUF_ROOT before it runs cosign")
	}
}

func TestNVKRCommand_ReadsAnonymouslyWithoutCredentials(t *testing.T) {
	binary, dir := fakeNVKR(t, authenticityFixture(t), "", 0, false)
	cmd, err := NewNVKRCommand(NVKRCommandConfig{
		Binary: binary, CosignBinary: testCosign, CosignDigest: testCosignSHA,
		IdentityRegexp: testIdentity, Workspace: filepath.Join(dir, "workspace"),
	})
	require.NoError(t, err)
	_, err = cmd.Authenticate(t.Context(), testRelease)
	require.NoError(t, err)
	assert.Contains(t, recorded(t, dir, "args"), "--anonymous")
	for _, line := range recorded(t, dir, "env") {
		assert.False(t, strings.HasPrefix(line, "DOCKER_CONFIG="), "no registry credentials")
	}
}

func TestNVKRCommand_ClassifiesFailures(t *testing.T) {
	fixture := authenticityFixture(t)
	tests := []struct {
		name         string
		stdout       string
		stderr       string
		exit         int
		wantErr      string
		wantRejected bool
	}{
		{"untrusted signer is final", "", "nvkr: NVKR-E-UNTRUSTED-SIGNER: identity mismatch", 24, "exited 24: nvkr: NVKR-E-UNTRUSTED-SIGNER", true},
		{"missing provenance is final", "", "nvkr: NVKR-E-PROVENANCE-MISSING: no provenance", 45, "NVKR-E-PROVENANCE-MISSING", true},
		{"a failed verification is final", "", "nvkr: NVKR-E-VERIFY-FAILED: disk artifact lacks a producer binding", 22, "exited 22", true},
		{"an incomplete release is final", "", "nvkr: NVKR-E-RELEASE-INCOMPLETE: missing output", 41, "exited 41", true},
		{"an unverified reference is final", "", "nvkr: NVKR-E-UNVERIFIED-REF: not a release root", 43, "exited 43", true},
		{
			"signature-invalid is retried: nvkr also reports an unreachable registry with it", "",
			"nvkr: NVKR-E-SIGNATURE-INVALID: reading OCI verification bundle: dial tcp: i/o timeout", 19, "exited 19: nvkr: NVKR-E-SIGNATURE-INVALID", false,
		},
		{"registry unavailable is retried", "", "nvkr: NVKR-E-UNAVAILABLE: 503", 30, "exited 30", false},
		{"nvkr timeout is retried", "", "nvkr: NVKR-E-TIMEOUT: release authentication canceled", 31, "exited 31", false},
		{"a failed fetch is retried", "", "nvkr: NVKR-E-FETCH-FAILED: 401 Unauthorized", 20, "exited 20", false},
		{"refused registry credentials are retried", "", "nvkr: NVKR-E-REGISTRY-AUTH-FAILED: 401", 55, "exited 55", false},
		{"a full workspace is retried", "", "nvkr: NVKR-E-IMMUTABLE-VIOLATION: creating release inspection workspace: no space left on device", 47, "exited 47", false},
		{"a usage error is retried", "", "nvkr: NVKR-E-USAGE: unknown flag", 2, "exited 2", false},
		{"an internal error is retried", "", "nvkr: NVKR-E-INTERNAL: boom", 1, "exited 1", false},
		{"unknown result schema is retried", strings.Replace(fixture, "release-authenticity/v1", "release-authenticity/v2", 1), "", 0, "schema", false},
		{"result for another release is retried", strings.Replace(fixture, "cdcdcdcd", "dededede", 1), "", 0, "not " + testRelease, false},
		{
			"disk without a payload digest is retried",
			strings.Replace(fixture, `"payloadDigest": "sha256:abab`, `"payloadDigest": "md5:abab`, 1), "", 0, "no sha256 payload digest", false,
		},
		{"output that is not JSON is retried", "not json", "", 0, "decoding", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binary, dir := fakeNVKR(t, tt.stdout, tt.stderr, tt.exit, false)
			_, err := newTestCommand(t, binary, dir).Authenticate(t.Context(), testRelease)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, tt.wantRejected, errors.Is(err, shared.ErrImageRejected), "rejected")
		})
	}
}

func TestNVKRCommand_ClassifiesRunFailures(t *testing.T) {
	tests := []struct {
		name         string
		script       string // empty: no binary at all
		wantErr      string
		wantRejected bool
	}{
		{"a missing binary is retried", "", "no such file", false},
		{"a binary that cannot run is retried", "-", "permission denied", false},
		{"a run stopped by a signal is retried", "#!/bin/sh\nkill -KILL $$\n", "was stopped", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			binary := filepath.Join(dir, "nvkr")
			switch tt.script {
			case "":
			case "-":
				require.NoError(t, os.WriteFile(binary, []byte("#!/bin/sh\n"), 0o600))
			default:
				require.NoError(t, os.WriteFile(binary, []byte(tt.script), 0o700))
			}
			_, err := newTestCommand(t, binary, dir).Authenticate(t.Context(), testRelease)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, tt.wantRejected, errors.Is(err, shared.ErrImageRejected), "rejected")
		})
	}
}

func TestNVKRCommand_KilledAtTheCallerDeadline(t *testing.T) {
	binary, dir := fakeNVKR(t, "", "", 0, true)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := newTestCommand(t, binary, dir).Authenticate(ctx, testRelease)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, shared.ErrImageRejected, "an unfinished run is retryable")
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestNVKRCommand_KillTakesTheProcessGroup(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "nvkr")
	childPID := filepath.Join(dir, "child.pid")
	// The rename makes the PID file appear whole.
	script := "#!/bin/sh\nsleep 30 &\necho $! > '" + childPID + ".tmp'\nmv '" + childPID + ".tmp' '" + childPID + "'\nwait\n"
	require.NoError(t, os.WriteFile(binary, []byte(script), 0o700))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// Cancel once the child exists, however long a loaded machine takes to start it.
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(childPID); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	_, err := newTestCommand(t, binary, dir).Authenticate(ctx, testRelease)
	require.ErrorIs(t, err, context.Canceled)
	raw, err := os.ReadFile(childPID)
	require.NoError(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return syscall.Kill(pid, 0) != nil }, 5*time.Second, 50*time.Millisecond,
		"nvkr's child dies with it")
}

func TestNVKRCommand_CapsItsOutput(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "nvkr")
	// More stdout than the cap, and progress on stderr ahead of the final message.
	script := "#!/bin/sh\n" +
		"head -c " + strconv.Itoa(maxNVKRStdout+1024) + " /dev/zero\n" +
		"i=0; while [ $i -lt 2000 ]; do echo 'progress: reading release metadata .........................' >&2; i=$((i+1)); done\n" +
		"echo 'nvkr: NVKR-E-UNAVAILABLE: final message' >&2\n" +
		"exit 30\n"
	require.NoError(t, os.WriteFile(binary, []byte(script), 0o700))

	_, err := newTestCommand(t, binary, dir).Authenticate(t.Context(), testRelease)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "NVKR-E-UNAVAILABLE: final message", "stderr keeps its tail")
}

func TestOutputBuffers(t *testing.T) {
	head := &headBuffer{limit: 10}
	_, err := io.Copy(head, strings.NewReader(strings.Repeat("a", 100)))
	require.NoError(t, err)
	assert.Len(t, head.buf, 10)
	assert.True(t, head.truncated)

	tail := &tailBuffer{limit: 10}
	for _, chunk := range []string{"0123456789", "abc", "defghijklmnopq", "rs"} {
		_, err := io.Copy(tail, strings.NewReader(chunk))
		require.NoError(t, err)
		assert.LessOrEqual(t, len(tail.buf), 10)
	}
	assert.Equal(t, "jklmnopqrs", string(tail.buf))
}

func TestNVKRCommand_TruncatedOutputIsRetried(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "nvkr")
	script := "#!/bin/sh\nhead -c " + strconv.Itoa(maxNVKRStdout+1) + " /dev/zero\n"
	require.NoError(t, os.WriteFile(binary, []byte(script), 0o700))

	_, err := newTestCommand(t, binary, dir).Authenticate(t.Context(), testRelease)
	require.ErrorContains(t, err, "printed more than")
	require.NotErrorIs(t, err, shared.ErrImageRejected)
}

func TestNewNVKRCommand_RefusesALooseConfig(t *testing.T) {
	valid := NVKRCommandConfig{
		Binary: "/opt/nvkr/bin/nvkr", CosignBinary: testCosign, CosignDigest: testCosignSHA,
		IdentityRegexp: testIdentity, Workspace: "/var/lib/nvkr",
	}
	tests := []struct {
		name    string
		mutate  func(*NVKRCommandConfig)
		wantErr string
	}{
		{"relative nvkr binary", func(c *NVKRCommandConfig) { c.Binary = "nvkr" }, "nvkr binary"},
		{"relative workspace", func(c *NVKRCommandConfig) { c.Workspace = "workspace" }, "workspace"},
		{"relative registry credentials", func(c *NVKRCommandConfig) { c.DockerConfig = "docker" }, "registry credentials"},
		{"cosign not pinned", func(c *NVKRCommandConfig) { c.CosignDigest = "" }, "cosign digest"},
		{"no identity", func(c *NVKRCommandConfig) { c.IdentityRegexp = "" }, "no signer identity"},
		{"identity does not compile", func(c *NVKRCommandConfig) { c.IdentityRegexp = `^(unclosed$` }, "signer identity"},
		{"unknown evidence level", func(c *NVKRCommandConfig) { c.MinimumDiskEvidence = "vibes" }, "minimum disk evidence"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := valid
			tt.mutate(&cfg)
			_, err := NewNVKRCommand(cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
	_, err := NewNVKRCommand(valid)
	require.NoError(t, err)
}

// TestVerifier_WithNVKRCommand runs the verifier against the nvkr stand-in.
func TestVerifier_WithNVKRCommand(t *testing.T) {
	tests := []struct {
		name    string
		sha     string
		wantErr string
	}{
		{"signed amd64 disk passes", testSHA, ""},
		{"signed arm64 disk on an amd64 image is refused", strings.Repeat("ef", 32), "built for linux/arm64"},
		{"unsigned disk is refused", strings.Repeat("01", 32), "not the signed digest"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			binary, dir := fakeNVKR(t, authenticityFixture(t), "", 0, false)
			verifier := newTestVerifier(t, newTestCommand(t, binary, dir))
			err := verify(t, verifier, testImage(testRelease, renderedScript(testImager, tt.sha)))
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, shared.ErrImageRejected)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestFromConfig(t *testing.T) {
	dir := t.TempDir()
	executable := func(name string, mode os.FileMode) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"), mode))
		return path
	}
	tools := imageTools{nvkr: executable("nvkr", 0o755), cosign: executable("cosign", 0o755), cosignDigests: map[string]string{runtime.GOARCH: testCosignSHA}}
	nvkr := config.ImageVerificationNVKRConfig{Identity: testIdentity, Workspace: "/var/lib/nvkr"}
	imagers := map[string][]string{"amd64": {testImager}}

	verifier, err := fromConfig(imagers, nvkr, tools)
	require.NoError(t, err)
	require.NotNil(t, verifier)

	_, err = fromConfig(nil, nvkr, tools)
	require.ErrorContains(t, err, "no imager")

	loose := nvkr
	loose.Identity = `^(unclosed$`
	_, err = fromConfig(imagers, loose, tools)
	require.ErrorContains(t, err, "signer identity")

	otherArch := tools
	otherArch.cosignDigests = map[string]string{"riscv64": testCosignSHA}
	_, err = fromConfig(imagers, nvkr, otherArch)
	require.ErrorContains(t, err, "no cosign is pinned for "+runtime.GOARCH)

	missing := tools
	missing.nvkr = filepath.Join(dir, "absent")
	_, err = fromConfig(imagers, nvkr, missing)
	require.ErrorContains(t, err, "nvkr binary")

	notExecutable := tools
	notExecutable.cosign = executable("cosign-0644", 0o644)
	_, err = fromConfig(imagers, nvkr, notExecutable)
	require.ErrorContains(t, err, "cosign binary")
	require.ErrorContains(t, err, "not an executable file")

	// The controller image's own tools are absent here, so FromConfig stops at them.
	_, err = FromConfig(imagers, nvkr)
	require.ErrorContains(t, err, imageNVKRBinary)
}

// TestToolsMatchTheImage checks the tool paths and cosign digests against
// controller/Dockerfile, so a cosign bump changes both.
func TestToolsMatchTheImage(t *testing.T) {
	raw, err := os.ReadFile("../../Dockerfile")
	require.NoError(t, err)
	dockerfile := string(raw)

	digests := map[string]string{}
	for _, match := range regexp.MustCompile(`(?m)^ARG COSIGN_SHA256_([A-Z0-9]+)=([0-9a-f]{64})$`).FindAllStringSubmatch(dockerfile, -1) {
		digests[strings.ToLower(match[1])] = "sha256:" + match[2]
	}
	assert.Equal(t, map[string]string{"amd64": imageCosignDigestAMD64, "arm64": imageCosignDigestARM64}, digests)

	require.Equal(t, path.Dir(imageNVKRBinary), path.Dir(imageCosignBinary))
	assert.Contains(t, dockerfile, "COPY --from=nvkr-tools /out/nvkr/nvkr /out/nvkr/cosign "+path.Dir(imageNVKRBinary)+"/",
		"nvkr and cosign are not where the image puts them")

	// A deviation from NVKR's cosign names an owner and expires.
	match := regexp.MustCompile(`(?m)^ARG COSIGN_DEVIATION="(.*)"$`).FindStringSubmatch(dockerfile)
	require.NotNil(t, match, "controller/Dockerfile declares no COSIGN_DEVIATION")
	if match[1] == "" {
		return
	}
	record := regexp.MustCompile(`^owner=(@\S+) review=(\d{4}-\d{2}-\d{2}) \S`).FindStringSubmatch(match[1])
	require.NotNil(t, record, `COSIGN_DEVIATION must read "owner=@<handle> review=<YYYY-MM-DD> <why>"`)
	review, err := time.Parse(time.DateOnly, record[2])
	require.NoError(t, err)
	assert.False(t, time.Now().After(review.AddDate(0, 0, 1)),
		"the cosign deviation's review date %s has passed: %s should check whether NVKR has moved its pin, then renew or drop it", record[2], record[1])
}

// TestNVKRCosignPinCheck runs controller/hack/nvkr-cosign-pin-check.sh, which
// the image build runs against NVKR's qualification policy.
func TestNVKRCosignPinCheck(t *testing.T) {
	const (
		amd64Digest = "sha256:" + "aa"
		arm64Digest = "sha256:" + "bb"
		deviation   = "owner=@example review=2027-01-31 why"
	)
	policy := func(version string) string {
		return "name: nvke\ncosign:\n  version: " + version + "\n  platformDigests:\n    linux/amd64: " + amd64Digest +
			"\n    linux/arm64: " + arm64Digest + "\nsmoke:\n  version: v9.9.9\n"
	}
	tests := []struct {
		name      string
		policy    string
		ours      string
		digest    string
		deviation string
		wantErr   string
	}{
		{name: "NVKR's pin passes", policy: policy("v3.1.3"), ours: "v3.1.3", digest: arm64Digest},
		{name: "NVKR's pin with a deviation recorded fails", policy: policy("v3.1.3"), ours: "v3.1.3", digest: arm64Digest, deviation: deviation, wantErr: "remove COSIGN_DEVIATION"},
		{name: "another version without a deviation fails", policy: policy("v3.1.3"), ours: "v3.1.6", digest: "sha256:cc", wantErr: "record why in COSIGN_DEVIATION"},
		{name: "a newer patch with a deviation passes", policy: policy("v3.1.3"), ours: "v3.1.6", digest: "sha256:cc", deviation: deviation},
		{name: "a deviation NVKR has caught up with fails", policy: policy("v3.1.6"), ours: "v3.1.6", digest: "sha256:cc", deviation: deviation, wantErr: "at or past v3.1.6"},
		{name: "a deviation NVKR has passed fails", policy: policy("v3.1.7"), ours: "v3.1.6", digest: "sha256:cc", deviation: deviation, wantErr: "at or past v3.1.6"},
		{name: "a deviation to another minor line fails", policy: policy("v3.1.3"), ours: "v3.2.0", digest: "sha256:cc", deviation: deviation, wantErr: "newer patch of NVKR's v3.1 line"},
		{name: "an older version fails", policy: policy("v3.1.3"), ours: "v3.1.2", digest: "sha256:cc", deviation: deviation, wantErr: "at or past v3.1.2"},
		{name: "NVKR's version with another digest fails", policy: policy("v3.1.3"), ours: "v3.1.3", digest: "sha256:cc", wantErr: "is not NVKR's v3.1.3"},
		{name: "a policy without a cosign pin fails", policy: "name: nvke\nsmoke:\n  version: v9.9.9\n", ours: "v3.1.3", digest: arm64Digest, wantErr: "pins no cosign"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "policy.yaml")
			require.NoError(t, os.WriteFile(file, []byte(tt.policy), 0o600))
			out, err := exec.CommandContext(t.Context(), "sh", "../../hack/nvkr-cosign-pin-check.sh", file, "arm64", tt.ours, tt.digest, tt.deviation).CombinedOutput()
			if tt.wantErr == "" {
				require.NoError(t, err, "%s", out)
				return
			}
			require.Error(t, err)
			assert.Contains(t, string(out), tt.wantErr)
		})
	}
}
