// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package imageprovenance is the NICo image pre-flight's verifier
// (shared.ImageVerifier). An image passes when its
// nvke.nvidia.com/nvkr-release annotation names a release by digest, that
// release authenticates, and its iPXE script chains a configured imager with
// an image_sha the release signed for the image's architecture. The imager
// refuses a disk whose bytes do not match image_sha.
package imageprovenance

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"time"

	internalv1 "github.com/dsx-ai-factory/nvke/controller/k8s-apis/v1"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
)

const (
	// DefaultAuthenticationTimeout bounds one release authentication, as nvkr's
	// default does.
	DefaultAuthenticationTimeout = time.Hour
	// failureRetry is how long a failure is reused before the next attempt.
	failureRetry = time.Minute
	// maxAuthentications bounds the nvkr and cosign processes running at once.
	maxAuthentications = 2

	diskOS     = "linux"
	diskFormat = "qcow2"

	// The tools controller/Dockerfile puts in the controller image, and
	// cosign's sha256 per architecture. TestToolsMatchTheImage keeps them in
	// step with the Dockerfile.
	imageNVKRBinary        = "/opt/nvkr/bin/nvkr"
	imageCosignBinary      = "/opt/nvkr/bin/cosign"
	imageCosignDigestAMD64 = "sha256:318a99ade4156a0c4113aa983b46c0a0830fa7896a096c63121ee47b610a94c6"
	imageCosignDigestARM64 = "sha256:bbb2ebc765f483cf9fac42da8763dddc2b55b350ee12ea0c44a520a6d6d52334"
)

var releaseDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// Config configures a Verifier.
type Config struct {
	Authenticator Authenticator
	// Imagers lists, per architecture, the imager URLs a script may chain.
	Imagers map[string][]string
}

// Verifier is a shared.ImageVerifier backed by NVKR releases.
type Verifier struct {
	imagers  map[string][]string
	releases *releaseCache
}

// New returns a Verifier for cfg.
func New(cfg Config) (*Verifier, error) {
	if cfg.Authenticator == nil {
		return nil, errors.New("image provenance verifier: no release authenticator")
	}
	if len(cfg.Imagers) == 0 {
		return nil, errors.New("image provenance verifier: no imager is configured for any architecture")
	}
	for arch, urls := range cfg.Imagers {
		if arch != "amd64" && arch != "arm64" {
			return nil, fmt.Errorf("image provenance verifier: imagers architecture %q is not amd64 or arm64", arch)
		}
		for _, url := range urls {
			if !strings.HasPrefix(url, "https://") || strings.ContainsAny(url, " \t\n") {
				return nil, fmt.Errorf("image provenance verifier: imager %q for %s is not a literal https URL", url, arch)
			}
		}
	}
	return &Verifier{
		imagers:  cfg.Imagers,
		releases: newReleaseCache(cfg.Authenticator, DefaultAuthenticationTimeout, failureRetry),
	}, nil
}

// imageTools are the nvkr and cosign a verifier runs.
type imageTools struct {
	nvkr, cosign string
	// cosignDigests is cosign's sha256 per architecture.
	cosignDigests map[string]string
}

// FromConfig builds the verifier the controller configuration describes, with
// the nvkr and cosign in the controller image.
func FromConfig(imagers map[string][]string, nvkr config.ImageVerificationNVKRConfig) (*Verifier, error) {
	return fromConfig(imagers, nvkr, imageTools{
		nvkr:          imageNVKRBinary,
		cosign:        imageCosignBinary,
		cosignDigests: map[string]string{"amd64": imageCosignDigestAMD64, "arm64": imageCosignDigestARM64},
	})
}

func fromConfig(imagers map[string][]string, nvkr config.ImageVerificationNVKRConfig, tools imageTools) (*Verifier, error) {
	cosignDigest, ok := tools.cosignDigests[runtime.GOARCH]
	if !ok {
		return nil, fmt.Errorf("image provenance verifier: no cosign is pinned for %s, the controller's architecture", runtime.GOARCH)
	}
	auth, err := NewNVKRCommand(NVKRCommandConfig{
		Binary:              tools.nvkr,
		CosignBinary:        tools.cosign,
		CosignDigest:        cosignDigest,
		IdentityRegexp:      nvkr.Identity,
		Issuer:              nvkr.Issuer,
		MinimumDiskEvidence: nvkr.MinimumDiskEvidence,
		Workspace:           nvkr.Workspace,
		DockerConfig:        nvkr.DockerConfig,
	})
	if err != nil {
		return nil, err
	}
	for _, tool := range []struct{ name, path string }{{"nvkr binary", tools.nvkr}, {"cosign binary", tools.cosign}} {
		if err := requireExecutable(tool.path); err != nil {
			return nil, fmt.Errorf("image provenance verifier: %s: %w", tool.name, err)
		}
	}
	return New(Config{Authenticator: auth, Imagers: imagers})
}

// requireExecutable refuses a path that is not a regular file with an
// executable bit, so a broken image stops startup instead of every node.
func requireExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s is not an executable file", path)
	}
	return nil
}

// VerifyImage implements shared.ImageVerifier. Checks that need no network
// run first.
func (v *Verifier) VerifyImage(ctx context.Context, image *internalv1.MachineImage) error {
	reference, err := releaseReference(image)
	if err != nil {
		return err
	}
	arch := image.Spec.Architecture
	imagers := v.imagers[arch]
	if len(imagers) == 0 {
		return rejectf("no imager is configured for architecture %q", arch)
	}
	boot, err := parseScript(image.Spec.NICo.IPXEScript)
	if err != nil {
		return rejectf("iPXE script: %v", err)
	}
	if !slices.Contains(imagers, boot.imagerURL) {
		return rejectf("the script chains imager %s, which is not configured for %s", boot.imagerURL, arch)
	}

	release, err := v.releases.get(ctx, reference)
	if err != nil {
		return fmt.Errorf("authenticating NVKR release %s: %w", reference, err)
	}
	return matchDisk(release, arch, boot.imageSHA)
}

func releaseReference(image *internalv1.MachineImage) (string, error) {
	reference, ok := keys.NVKRRelease.Get(image.Annotations)
	if !ok {
		return "", rejectf("no %s annotation names the NVKR release it came from", keys.NVKRRelease.String())
	}
	repository, digest, found := strings.Cut(reference, "@")
	if !found || repository == "" || strings.ContainsAny(repository, " \t\n") || !releaseDigest.MatchString(digest) {
		return "", rejectf("%s %q is not a release reference by sha256 digest", keys.NVKRRelease.String(), reference)
	}
	return reference, nil
}

// matchDisk requires imageSHA to be a signed linux qcow2 disk for arch.
func matchDisk(release Release, arch, imageSHA string) error {
	want := "sha256:" + imageSHA
	for _, disk := range release.Disks {
		if disk.PayloadDigest != want {
			continue
		}
		if disk.OS != diskOS || disk.Architecture != arch || disk.Format != diskFormat {
			return rejectf("image_sha is disk %s of release %s, built for %s/%s as %s, not %s/%s as %s",
				disk.Name, release.Reference, disk.OS, disk.Architecture, disk.Format, diskOS, arch, diskFormat)
		}
		return nil
	}
	return rejectf("image_sha %s is not the signed digest of any disk in release %s", imageSHA, release.Reference)
}

func rejectf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", shared.ErrImageRejected, fmt.Sprintf(format, args...))
}
