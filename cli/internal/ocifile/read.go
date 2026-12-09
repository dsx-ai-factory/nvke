// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package ocifile reads files packaged as single-layer OCI artifacts.
package ocifile

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
)

const maxManifestBytes = 8 << 20

// File holds the verified layer bytes and the OCI manifest that describes them.
type File struct {
	Bytes    []byte
	Manifest ocispec.Manifest
}

// Read fetches a single-layer OCI file artifact from store by manifest digest.
// It verifies the manifest and layer bytes against their descriptors and rejects
// a file larger than maxBytes. Callers interpret the bytes and establish trust.
func Read(ctx context.Context, store oras.ReadOnlyTarget, reference string, maxBytes int64) (File, error) {
	pin := digest.Digest(reference)
	if err := pin.Validate(); err != nil {
		return File{}, fmt.Errorf("OCI file requires a valid manifest digest: %w", err)
	}
	if maxBytes <= 0 {
		return File{}, fmt.Errorf("OCI file size limit must be positive")
	}

	desc, err := store.Resolve(ctx, pin.String())
	if err != nil {
		return File{}, fmt.Errorf("resolving OCI file manifest: %w", err)
	}
	if desc.Digest != pin || desc.MediaType != ocispec.MediaTypeImageManifest {
		return File{}, fmt.Errorf("OCI file requires an image manifest matching digest %s", pin)
	}
	if desc.Size <= 0 || desc.Size > maxManifestBytes {
		return File{}, fmt.Errorf("OCI file manifest size %d is outside the allowed range (1–%d bytes)", desc.Size, maxManifestBytes)
	}
	raw, err := content.FetchAll(ctx, store, desc)
	if err != nil {
		return File{}, fmt.Errorf("reading OCI file manifest: %w", err)
	}

	var manifest ocispec.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return File{}, fmt.Errorf("decoding OCI file manifest: %w", err)
	}
	if manifest.SchemaVersion != 2 || len(manifest.Layers) != 1 {
		return File{}, fmt.Errorf("OCI file requires a version 2 image manifest with exactly one layer")
	}
	layer := manifest.Layers[0]
	if err := layer.Digest.Validate(); err != nil {
		return File{}, fmt.Errorf("invalid OCI file layer digest: %w", err)
	}
	if layer.Size < 0 || layer.Size > maxBytes {
		return File{}, fmt.Errorf("OCI file layer size %d is outside the allowed range (0–%d bytes)", layer.Size, maxBytes)
	}
	payload, err := content.FetchAll(ctx, store, layer)
	if err != nil {
		return File{}, fmt.Errorf("reading OCI file layer: %w", err)
	}
	return File{Bytes: payload, Manifest: manifest}, nil
}
