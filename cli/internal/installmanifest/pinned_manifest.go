// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/opencontainers/go-digest"
	"oras.land/oras-go/v2"

	"github.com/dsx-ai-factory/nvke/cli/internal/ocifile"
	"github.com/dsx-ai-factory/nvke/cli/schemas/v1alpha1"
)

const (
	maxManifestBytes = 1 << 20 // 1 MiB

	registryScheme = "oci://"
	fileScheme     = "file:./"
)

// PinnedManifest is the install manifest that a management plane document pins.
type PinnedManifest struct {
	v1alpha1.InstallManifest
	// Dir is the absolute directory of the manifest file. A local bundle location is relative to it.
	// It is empty for a manifest from a registry.
	Dir string
}

// ReadPinnedManifest returns the install manifest that ref pins.
// ref is the installManifestRef of a management plane document in directory dir, which the document schema has checked.
// ReadPinnedManifest checks the manifest against the digest in ref. It checks no signature.
func ReadPinnedManifest(ctx context.Context, ref, dir string, openRepository func(string) (oras.ReadOnlyTarget, error)) (*PinnedManifest, error) {
	source, pin, _ := strings.Cut(ref, "@")
	var raw []byte
	manifestDir := ""
	if repository, inRegistry := strings.CutPrefix(source, registryScheme); inRegistry {
		store, err := openRepository(repository)
		if err != nil {
			return nil, fmt.Errorf("open repository %s: %w", repository, err)
		}
		file, err := ocifile.Read(ctx, store, pin, maxManifestBytes)
		if err != nil {
			return nil, fmt.Errorf("read install manifest %s: %w", ref, err)
		}
		raw = file.Bytes
	} else {
		path := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(source, fileScheme)))
		var err error
		raw, err = readManifestFile(ctx, path, digest.Digest(pin))
		if err != nil {
			return nil, fmt.Errorf("read install manifest %s: %w", path, err)
		}
		manifestDir = filepath.Dir(path)
	}
	manifest, err := v1alpha1.DecodeInstallManifest(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", ref, err)
	}
	return &PinnedManifest{InstallManifest: manifest, Dir: manifestDir}, nil
}

// bundleDescriptor resolves the location of bundle to a repository or to a local archive.
func (m *PinnedManifest) bundleDescriptor(bundle v1alpha1.Bundle) (bundleDescriptor, error) {
	d := bundleDescriptor{Digest: bundle.Digest, DeploymentTool: DeploymentTool(bundle.DeploymentTool)}
	repository, inRegistry := strings.CutPrefix(bundle.Location, registryScheme)
	file, inFile := strings.CutPrefix(bundle.Location, fileScheme)
	switch {
	case inRegistry:
		d.Repository = repository
	case !inFile:
		return bundleDescriptor{}, fmt.Errorf("location %q must start with %s or %s", bundle.Location, registryScheme, fileScheme)
	case m.Dir == "":
		return bundleDescriptor{}, fmt.Errorf("location %s: an install manifest from a registry requires %s bundle locations", bundle.Location, registryScheme)
	default:
		d.LocalArchive = filepath.Join(m.Dir, filepath.FromSlash(file))
	}
	return d, nil
}

func readManifestFile(ctx context.Context, path string, pin digest.Digest) ([]byte, error) {
	// O_NONBLOCK keeps a FIFO without a writer from blocking the open.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxManifestBytes {
		return nil, fmt.Errorf("must be a regular file of at most %d MiB", maxManifestBytes>>20)
	}
	raw, err := io.ReadAll(io.LimitReader(contextReader{ctx, f}, maxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxManifestBytes {
		return nil, fmt.Errorf("file exceeds %d MiB", maxManifestBytes>>20)
	}
	if got := digest.FromBytes(raw); got != pin {
		return nil, fmt.Errorf("digest is %s, the management plane document pins %s", got, pin)
	}
	return raw, nil
}
