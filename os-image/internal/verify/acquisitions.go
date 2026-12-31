// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package verify

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
)

// CaptureSchema is the schemaVersion of the apt acquisition capture's manifest,
// as packer/scripts/capture-apt-acquisitions.py writes it.
const CaptureSchema = "nkd.dev/package-acquisitions/v1"

// maxCaptureManifest is the recorder's own limit on manifest.json.
const maxCaptureManifest = 8 << 20

// ErrInvalidCapture reports a capture tar that is not one the recorder writes,
// or whose package bytes are not the ones its manifest names.
var ErrInvalidCapture = errors.New("invalid apt acquisition capture")

// ErrCaptureArch reports a capture taken for another architecture than the
// one compared.
var ErrCaptureArch = errors.New("capture is for another architecture")

var captureDigest = regexp.MustCompile(`^sha256:([0-9a-f]{64})$`)

// Capture is the manifest of an apt acquisition capture: the archives apt
// consumed during the build, each by sha256 and size.
type Capture struct {
	SchemaVersion string            `json:"schemaVersion"`
	Architecture  string            `json:"architecture"`
	Scope         string            `json:"scope"`
	Packages      []CapturedArchive `json:"packages"`
}

// CapturedArchive is one archive apt consumed. RepositoryURIs are candidate
// locations from apt's metadata, not the source the bytes came from.
type CapturedArchive struct {
	Name           string   `json:"name"`
	Version        string   `json:"version"`
	Architecture   string   `json:"architecture"`
	Digest         string   `json:"digest"`
	Size           int64    `json:"size"`
	Path           string   `json:"path"`
	RepositoryURIs []string `json:"repositoryUris"`
}

// SHA256 is the archive's digest as bare hex, the form the lock uses.
func (a CapturedArchive) SHA256() string {
	m := captureDigest.FindStringSubmatch(a.Digest)
	if m == nil {
		return ""
	}
	return m[1]
}

// ReadCapture reads the capture tar: manifest.json first, then one member per
// archive. It hashes every member and fails unless each is exactly the archive
// the manifest names, so the result describes bytes, not claims.
func ReadCapture(r io.Reader) (*Capture, error) {
	tr := tar.NewReader(r)
	hdr, err := tr.Next()
	if err != nil {
		return nil, fmt.Errorf("%w: reading the first member: %w", ErrInvalidCapture, err)
	}
	if hdr.Name != "manifest.json" {
		return nil, fmt.Errorf("%w: the first member is %q, not manifest.json", ErrInvalidCapture, hdr.Name)
	}
	raw, err := io.ReadAll(io.LimitReader(tr, maxCaptureManifest+1))
	if err != nil {
		return nil, fmt.Errorf("%w: reading manifest.json: %w", ErrInvalidCapture, err)
	}
	if len(raw) > maxCaptureManifest {
		return nil, fmt.Errorf("%w: manifest.json exceeds %d bytes", ErrInvalidCapture, maxCaptureManifest)
	}
	c, err := parseCapture(raw)
	if err != nil {
		return nil, err
	}

	want := map[string]CapturedArchive{}
	for _, p := range c.Packages {
		want[p.Path] = p
	}
	seen := map[string]bool{}
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidCapture, err)
		}
		p, ok := want[hdr.Name]
		switch {
		case !ok:
			return nil, fmt.Errorf("%w: member %q is not in the manifest", ErrInvalidCapture, hdr.Name)
		case seen[hdr.Name]:
			return nil, fmt.Errorf("%w: member %q is repeated", ErrInvalidCapture, hdr.Name)
		case hdr.Typeflag != tar.TypeReg:
			return nil, fmt.Errorf("%w: member %q is not a regular file", ErrInvalidCapture, hdr.Name)
		}
		seen[hdr.Name] = true
		h := sha256.New()
		n, err := io.Copy(h, tr)
		if err != nil {
			return nil, fmt.Errorf("%w: reading %q: %w", ErrInvalidCapture, hdr.Name, err)
		}
		if n != p.Size || hex.EncodeToString(h.Sum(nil)) != p.SHA256() {
			return nil, fmt.Errorf("%w: %s %s:%s: member %q is not the size and sha256 the manifest records",
				ErrInvalidCapture, p.Name, p.Version, p.Architecture, hdr.Name)
		}
	}
	for path, p := range want {
		if !seen[path] {
			return nil, fmt.Errorf("%w: %s %s:%s has no member %q", ErrInvalidCapture, p.Name, p.Version, p.Architecture, path)
		}
	}
	return c, nil
}

func parseCapture(raw []byte) (*Capture, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Capture
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%w: manifest.json: %w", ErrInvalidCapture, err)
	}
	if c.SchemaVersion != CaptureSchema {
		return nil, fmt.Errorf("%w: schemaVersion %q, want %q", ErrInvalidCapture, c.SchemaVersion, CaptureSchema)
	}
	if c.Architecture == "" || len(c.Packages) == 0 {
		return nil, fmt.Errorf("%w: manifest.json needs an architecture and packages", ErrInvalidCapture)
	}
	paths := map[string]bool{}
	for i, p := range c.Packages {
		sum := p.SHA256()
		switch {
		case p.Name == "" || p.Version == "" || p.Architecture == "":
			return nil, fmt.Errorf("%w: packages[%d] needs a name, version and architecture", ErrInvalidCapture, i)
		case sum == "":
			return nil, fmt.Errorf("%w: packages[%d].digest %q is not sha256:<64 hex>", ErrInvalidCapture, i, p.Digest)
		case p.Size <= 0:
			return nil, fmt.Errorf("%w: packages[%d].size must be positive", ErrInvalidCapture, i)
		case p.Path != "packages/"+sum+".deb":
			return nil, fmt.Errorf("%w: packages[%d].path %q is not packages/<sha256>.deb", ErrInvalidCapture, i, p.Path)
		case paths[p.Path]:
			return nil, fmt.Errorf("%w: packages[%d] repeats %s", ErrInvalidCapture, i, p.Digest)
		}
		paths[p.Path] = true
	}
	return &c, nil
}
