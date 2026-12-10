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
	if desc.Digest != pin {
		return File{}, fmt.Errorf("OCI file manifest resolved to digest %s; want %s", desc.Digest, pin)
	}
	// ORAS resolves manifests below the top-level OCI layout index as blobs.
	switch desc.MediaType {
	case ocispec.MediaTypeImageManifest, "", "application/octet-stream":
	default:
		return File{}, fmt.Errorf("OCI file manifest descriptor has media type %q; want %q", desc.MediaType, ocispec.MediaTypeImageManifest)
	}
	raw, err := fetchBounded(ctx, store, desc, 1, maxManifestBytes)
	if err != nil {
		return File{}, fmt.Errorf("reading OCI file manifest: %w", err)
	}

	var manifest ocispec.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return File{}, fmt.Errorf("decoding OCI file manifest: %w", err)
	}
	if manifest.MediaType != "" && manifest.MediaType != ocispec.MediaTypeImageManifest {
		return File{}, fmt.Errorf("OCI file manifest has media type %q; want %q", manifest.MediaType, ocispec.MediaTypeImageManifest)
	}
	if manifest.SchemaVersion != 2 || len(manifest.Layers) != 1 {
		return File{}, fmt.Errorf("OCI file requires a version 2 image manifest with exactly one layer")
	}
	payload, err := fetchBounded(ctx, store, manifest.Layers[0], 0, maxBytes)
	if err != nil {
		return File{}, fmt.Errorf("reading OCI file layer: %w", err)
	}
	return File{Bytes: payload, Manifest: manifest}, nil
}

func fetchBounded(ctx context.Context, fetcher content.Fetcher, desc ocispec.Descriptor, minBytes, maxBytes int64) ([]byte, error) {
	if err := desc.Digest.Validate(); err != nil {
		return nil, fmt.Errorf("invalid digest: %w", err)
	}
	if desc.Size < minBytes || desc.Size > maxBytes {
		return nil, fmt.Errorf("size %d is outside the allowed range (%d–%d bytes)", desc.Size, minBytes, maxBytes)
	}
	return content.FetchAll(ctx, fetcher, desc)
}
