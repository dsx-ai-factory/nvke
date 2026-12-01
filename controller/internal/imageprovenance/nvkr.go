// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imageprovenance

// The controller runs a pinned nvkr binary rather than importing NVKR's Go
// module: its JSON result and exit codes are NVKR's consumer contract.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
)

const (
	// DefaultNVKRIssuer is GitHub Actions, which signs NVKR releases.
	DefaultNVKRIssuer = "https://token.actions.githubusercontent.com"

	nvkrAuthenticitySchema = "nvkr.dev/release-authenticity/v1"
	nvkrLane               = "pipeline-attested"
	nvkrScope              = "authenticity"
	nvkrDiskKind           = "disk-image"

	maxNVKRStdout  = 16 << 20
	maxNVKRStderr  = 64 << 10
	minNVKRTimeout = 100 * time.Millisecond
	// nvkrWaitDelay bounds the wait after a kill: cosign children can hold
	// nvkr's pipes open.
	nvkrWaitDelay = 10 * time.Second

	// nvkr's exit codes for a verdict on the Release itself
	// (pkg/nvkr/errors); see nvkrFailure.
	nvkrExitVerifyFailed      = 22
	nvkrExitUntrustedSigner   = 24
	nvkrExitReleaseIncomplete = 41
	nvkrExitUnverifiedRef     = 43
	nvkrExitProvenanceMissing = 45
)

// NVKRCommandConfig configures an NVKRCommand. Paths are absolute.
type NVKRCommandConfig struct {
	Binary       string
	CosignBinary string
	// CosignDigest is the sha256 nvkr requires the cosign binary to have.
	CosignDigest string
	// IdentityRegexp is the signer identity. It must match the whole identity:
	// nvkr receives it wrapped in ^(?: and )$.
	IdentityRegexp string
	// Issuer defaults to DefaultNVKRIssuer.
	Issuer string
	// MinimumDiskEvidence defaults to nvkr's own default when empty.
	MinimumDiskEvidence string
	// Workspace holds nvkr's temporary files and per-run workspace, so the
	// rest of the filesystem can be read-only. nvkr removes each run's files.
	Workspace string
	// DockerConfig holds the registry credentials' config.json. Empty reads
	// anonymously.
	DockerConfig string
}

// NVKRCommand is an Authenticator that runs
// `nvkr release verify --scope authenticity`, which checks signatures and
// evidence without downloading disks.
type NVKRCommand struct {
	cfg NVKRCommandConfig
}

// NewNVKRCommand returns an NVKRCommand for cfg, refusing an unpinned policy.
func NewNVKRCommand(cfg NVKRCommandConfig) (*NVKRCommand, error) {
	for _, path := range []struct{ name, value string }{
		{"nvkr binary", cfg.Binary}, {"cosign binary", cfg.CosignBinary}, {"workspace", cfg.Workspace},
	} {
		if !filepath.IsAbs(path.value) {
			return nil, fmt.Errorf("nvkr authenticator: %s %q is not an absolute path", path.name, path.value)
		}
	}
	if cfg.DockerConfig != "" && !filepath.IsAbs(cfg.DockerConfig) {
		return nil, fmt.Errorf("nvkr authenticator: registry credentials directory %q is not an absolute path", cfg.DockerConfig)
	}
	if !releaseDigest.MatchString(cfg.CosignDigest) {
		return nil, fmt.Errorf("nvkr authenticator: cosign digest %q is not sha256:<64 hex>", cfg.CosignDigest)
	}
	if cfg.IdentityRegexp == "" {
		return nil, errors.New("nvkr authenticator: no signer identity is configured")
	}
	if _, err := regexp.Compile(anchored(cfg.IdentityRegexp)); err != nil {
		return nil, fmt.Errorf("nvkr authenticator: signer identity: %w", err)
	}
	switch cfg.MinimumDiskEvidence {
	case "", "build-provenance-v1", "packages", "strict":
	default:
		return nil, fmt.Errorf("nvkr authenticator: unknown minimum disk evidence %q", cfg.MinimumDiskEvidence)
	}
	if cfg.Issuer == "" {
		cfg.Issuer = DefaultNVKRIssuer
	}
	return &NVKRCommand{cfg: cfg}, nil
}

// Authenticate implements Authenticator.
func (n *NVKRCommand) Authenticate(ctx context.Context, reference string) (Release, error) {
	for _, dir := range []string{n.runsDir(), n.tempDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return Release{}, fmt.Errorf("creating nvkr workspace: %w", err)
		}
	}
	args, err := n.args(ctx, reference)
	if err != nil {
		return Release{}, err
	}
	//nolint:gosec // G204: the binary and every flag come from controller configuration; the reference is repository@sha256:<hex>.
	cmd := exec.CommandContext(ctx, n.cfg.Binary, args...)
	cmd.Env = n.environment()
	// nvkr runs cosign; a kill takes the whole process group, so no child
	// outlives nvkr in a controller that does not reap orphans.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = nvkrWaitDelay
	stdout := &headBuffer{limit: maxNVKRStdout}
	stderr := &tailBuffer{limit: maxNVKRStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		return Release{}, nvkrFailure(ctx, err, string(stderr.buf))
	}
	// Output this controller cannot use is not a verdict on the Release, so
	// it stays retryable, like any other failure to reach one.
	if stdout.truncated {
		return Release{}, fmt.Errorf("nvkr release verify printed more than %d bytes", maxNVKRStdout)
	}
	return parseAuthenticity(stdout.buf, reference)
}

func (n *NVKRCommand) args(ctx context.Context, reference string) ([]string, error) {
	args := []string{
		"release", "verify",
		"--reference", reference,
		"--lane", nvkrLane,
		"--scope", nvkrScope,
		"--identity", anchored(n.cfg.IdentityRegexp),
		"--issuer", n.cfg.Issuer,
		"--cosign", n.cfg.CosignBinary,
		"--cosign-digest", n.cfg.CosignDigest,
		"--workspace", n.runsDir(),
		"--ui", "plain",
	}
	// NVKR's quickstart reads public releases with --anonymous.
	if n.cfg.DockerConfig == "" {
		args = append(args, "--anonymous")
	}
	if n.cfg.MinimumDiskEvidence != "" {
		args = append(args, "--minimum-disk-evidence", n.cfg.MinimumDiskEvidence)
	}
	// Inside the caller's deadline, so nvkr times out before it is killed.
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		timeout := (remaining - remaining/20).Round(time.Millisecond)
		if timeout < minNVKRTimeout {
			return nil, fmt.Errorf("no time left to run nvkr: %w", context.DeadlineExceeded)
		}
		args = append(args, "--timeout", timeout.String())
	}
	return args, nil
}

// nvkrFailure stops a node for good only on nvkr's verdict that the Release
// fails: VERIFY-FAILED, UNTRUSTED-SIGNER, RELEASE-INCOMPLETE, UNVERIFIED-REF or
// PROVENANCE-MISSING. Every other failure is retryable: a network, registry,
// credential or disk problem, a crash, a kill, or a binary that cannot run.
// NVKR's own Retryable is narrower because it answers another question,
// whether a gate may rerun its command now. Here it decides whether a node
// stays pending, and anything short of a verdict on the Release can still
// change.
func nvkrFailure(ctx context.Context, err error, stderr string) error {
	detail := lastLine(stderr)
	if ctx.Err() != nil {
		return fmt.Errorf("nvkr release verify did not finish: %w", ctx.Err())
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return fmt.Errorf("running nvkr: %w", err)
	}
	switch code := exitErr.ExitCode(); code {
	case nvkrExitVerifyFailed, nvkrExitUntrustedSigner, nvkrExitReleaseIncomplete, nvkrExitUnverifiedRef, nvkrExitProvenanceMissing:
		return fmt.Errorf("%w: nvkr release verify exited %d: %s", shared.ErrImageRejected, code, detail)
	case -1:
		return fmt.Errorf("nvkr release verify was stopped (%w): %s", exitErr, detail)
	default:
		return fmt.Errorf("nvkr release verify exited %d: %s", code, detail)
	}
}

// environment is all nvkr gets: from the controller's own, only PATH, HOME,
// CA and proxy settings; credentials and cache paths come from the config.
func (n *NVKRCommand) environment() []string {
	var env []string
	for _, name := range []string{
		"HOME", "PATH", "SSL_CERT_FILE", "SSL_CERT_DIR",
		"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "no_proxy",
	} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	// Without its metadata cache, which never evicts, nvkr reads each run into
	// a directory under --workspace and removes it afterwards.
	env = append(env, "TMPDIR="+n.tempDir(), "NVKR_METADATA_CACHE=off")
	if n.cfg.DockerConfig != "" {
		env = append(env, "DOCKER_CONFIG="+n.cfg.DockerConfig)
	}
	return env
}

func (n *NVKRCommand) tempDir() string { return filepath.Join(n.cfg.Workspace, "tmp") }

func (n *NVKRCommand) runsDir() string { return filepath.Join(n.cfg.Workspace, "runs") }

// anchored makes identity match a whole signer identity: nvkr and cosign
// match it unanchored, and ^a|b$ anchors only its ends.
func anchored(identity string) string { return "^(?:" + identity + ")$" }

// nvkrAuthenticity is the part of nvkr's result the verifier reads.
type nvkrAuthenticity struct {
	SchemaVersion string `json:"schemaVersion"`
	Subject       string `json:"subject"`
	Scope         string `json:"scope"`
	Artifacts     []struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
		OS   string `json:"os"`
		Arch string `json:"arch"`
		Disk *struct {
			Format        string `json:"format"`
			PayloadDigest string `json:"payloadDigest"`
		} `json:"disk"`
	} `json:"artifacts"`
}

func parseAuthenticity(raw []byte, reference string) (Release, error) {
	var result nvkrAuthenticity
	if err := json.Unmarshal(raw, &result); err != nil {
		return Release{}, fmt.Errorf("decoding nvkr release verify output: %w", err)
	}
	if result.SchemaVersion != nvkrAuthenticitySchema {
		return Release{}, fmt.Errorf("nvkr result schema is %q, want %q", result.SchemaVersion, nvkrAuthenticitySchema)
	}
	if result.Subject != reference || result.Scope != nvkrScope {
		return Release{}, fmt.Errorf("nvkr authenticated %s at scope %q, not %s at scope %q", result.Subject, result.Scope, reference, nvkrScope)
	}
	release := Release{Reference: reference}
	for _, artifact := range result.Artifacts {
		if artifact.Kind != nvkrDiskKind {
			continue
		}
		if artifact.Disk == nil || !releaseDigest.MatchString(artifact.Disk.PayloadDigest) {
			return Release{}, fmt.Errorf("nvkr result: disk %s has no sha256 payload digest", artifact.Name)
		}
		release.Disks = append(release.Disks, Disk{
			Name:          artifact.Name,
			OS:            artifact.OS,
			Architecture:  artifact.Arch,
			Format:        artifact.Disk.Format,
			PayloadDigest: artifact.Disk.PayloadDigest,
		})
	}
	return release, nil
}

func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	line := strings.TrimSpace(lines[len(lines)-1])
	const maxDetail = 512
	if len(line) > maxDetail {
		line = line[:maxDetail] + "…"
	}
	if line == "" {
		return "(no message)"
	}
	return line
}

// headBuffer keeps the first limit bytes written to it. It has no ReadFrom,
// so os/exec cannot copy past the limit.
type headBuffer struct {
	buf       []byte
	limit     int
	truncated bool
}

func (b *headBuffer) Write(p []byte) (int, error) {
	if room := b.limit - len(b.buf); room < len(p) {
		b.truncated = true
		b.buf = append(b.buf, p[:max(room, 0)]...)
		return len(p), nil
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

// tailBuffer keeps the last limit bytes written to it: nvkr's final message
// follows its progress output.
type tailBuffer struct {
	buf   []byte
	limit int
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	if len(p) >= b.limit {
		b.buf = append(b.buf[:0], p[len(p)-b.limit:]...)
		return len(p), nil
	}
	if over := len(b.buf) + len(p) - b.limit; over > 0 {
		b.buf = append(b.buf[:0], b.buf[over:]...)
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}
