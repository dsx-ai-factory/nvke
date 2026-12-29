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

// ReadPinnedManifest reads the install manifest that ref pins and returns it with the bundles it selects.
// ref is the installManifestRef of a management plane document in directory dir.
// openRepository opens the repository of a manifest that ref names in a registry.
// ReadPinnedManifest checks the bytes against the digest in ref. It checks no signature.
func ReadPinnedManifest(
	ctx context.Context,
	ref, dir string,
	openRepository func(string) (oras.ReadOnlyTarget, error),
) (v1alpha1.InstallManifest, map[BundleType]BundleDescriptor, error) {
	source, pin, _ := strings.Cut(ref, "@")
	var raw []byte
	// A manifest file resolves local bundle archives from its own directory.
	manifestDir := ""
	if repository, inRegistry := strings.CutPrefix(source, registryScheme); inRegistry {
		store, err := openRepository(repository)
		if err != nil {
			return v1alpha1.InstallManifest{}, nil, fmt.Errorf("open repository %s: %w", repository, err)
		}
		file, err := ocifile.Read(ctx, store, pin, maxManifestBytes)
		if err != nil {
			return v1alpha1.InstallManifest{}, nil, fmt.Errorf("read install manifest %s: %w", ref, err)
		}
		raw = file.Bytes
	} else {
		path := filepath.Join(dir, filepath.FromSlash(strings.TrimPrefix(source, fileScheme)))
		var err error
		raw, err = readManifestFile(path, digest.Digest(pin))
		if err != nil {
			return v1alpha1.InstallManifest{}, nil, fmt.Errorf("read install manifest %s: %w", path, err)
		}
		manifestDir = filepath.Dir(path)
	}
	manifest, err := v1alpha1.DecodeInstallManifest(raw)
	if err != nil {
		return v1alpha1.InstallManifest{}, nil, fmt.Errorf("%s: %w", ref, err)
	}
	bundles := map[BundleType]BundleDescriptor{}
	selected := map[BundleType]*v1alpha1.Bundle{SeedBundle: &manifest.Spec.SeedBundle, ManagementPlaneBundle: manifest.Spec.ManagementPlaneBundle}
	for _, bundleType := range bundleTypes {
		bundle := selected[bundleType]
		if bundle == nil {
			continue
		}
		descriptor := BundleDescriptor{Digest: bundle.Digest, DeploymentTool: DeploymentTool(bundle.DeploymentTool)}
		if repository, inRegistry := strings.CutPrefix(bundle.Location, registryScheme); inRegistry {
			descriptor.Repository = repository
		} else if manifestDir == "" {
			return v1alpha1.InstallManifest{}, nil, fmt.Errorf("%s: %s bundle location %s: an install manifest from a registry requires %s bundle locations",
				ref, bundleType, bundle.Location, registryScheme)
		} else {
			descriptor.LocalArchive = filepath.Join(manifestDir, filepath.FromSlash(strings.TrimPrefix(bundle.Location, fileScheme)))
		}
		bundles[bundleType] = descriptor
	}
	return manifest, bundles, nil
}

func readManifestFile(path string, pin digest.Digest) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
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
