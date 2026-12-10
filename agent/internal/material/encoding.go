// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package material

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// bundleFormatVersion is the version of the marshaled Bundle. An exporting
// node and an installing node can run different agent versions, so Unmarshal
// rejects a version it doesn't know.
const bundleFormatVersion = 1

type wireBundle struct {
	Version int        `json:"version"`
	Files   []wireFile `json:"files"`
}

type wireFile struct {
	Name string `json:"name"`
	Data []byte `json:"data"`
}

// Marshal encodes the bundle. It fails when a file is empty, or when the
// encoding is over MaxBundleBytes, which Unmarshal rejects.
func (b *Bundle) Marshal() ([]byte, error) {
	files := b.Files()
	wire := wireBundle{Version: bundleFormatVersion, Files: make([]wireFile, 0, len(files))}
	for _, f := range files {
		if len(f.Content) == 0 {
			return nil, fmt.Errorf("%w: %s is empty", ErrMalformed, f.Name)
		}
		wire.Files = append(wire.Files, wireFile{Name: f.Name, Data: f.Content})
	}
	out, err := json.Marshal(wire)
	if err != nil {
		return nil, fmt.Errorf("encoding bundle: %w", err)
	}
	if len(out) > MaxBundleBytes {
		return nil, fmt.Errorf("%w: bundle is %d bytes, over the %d-byte limit", ErrMalformed, len(out), MaxBundleBytes)
	}
	return out, nil
}

// Unmarshal decodes a bundle that Marshal produced. It rejects input longer
// than maxBytes, an unknown format version, and any file set other than
// exactly the eight expected names, each present once and non-empty.
// Errors never include file contents.
func Unmarshal(data []byte, maxBytes int) (Bundle, error) {
	if len(data) > maxBytes {
		return Bundle{}, fmt.Errorf("%w: bundle is %d bytes, over the %d-byte limit", ErrMalformed, len(data), maxBytes)
	}

	var wire wireBundle
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		// The decoder's error can quote input, so it is not wrapped.
		return Bundle{}, fmt.Errorf("%w: bundle is not valid JSON", ErrMalformed)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Bundle{}, fmt.Errorf("%w: trailing data after bundle", ErrMalformed)
	}
	if wire.Version != bundleFormatVersion {
		return Bundle{}, fmt.Errorf("%w: unsupported bundle format version %d", ErrMalformed, wire.Version)
	}

	var bundle Bundle
	seen := make(map[string]struct{}, len(wire.Files))
	for _, f := range wire.Files {
		if _, dup := seen[f.Name]; dup {
			return Bundle{}, fmt.Errorf("%w: duplicate file %q", ErrMalformed, f.Name)
		}
		if err := bundle.Set(f.Name, f.Data); err != nil {
			return Bundle{}, err
		}
		if len(f.Data) == 0 {
			return Bundle{}, fmt.Errorf("%w: file %s is empty", ErrMalformed, f.Name)
		}
		seen[f.Name] = struct{}{}
	}
	for _, name := range FileNames() {
		if _, ok := seen[name]; !ok {
			return Bundle{}, fmt.Errorf("%w: missing file %s", ErrMalformed, name)
		}
	}
	return bundle, nil
}
