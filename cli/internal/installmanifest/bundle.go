// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package installmanifest verifies and stages the Helmfile bundles selected by a resolved install manifest.
package installmanifest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/opencontainers/go-digest"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/registry"

	"github.com/dsx-ai-factory/nvke/cli/internal/ocifile"
)

const (
	artifactType    = "application/vnd.nvke.install.v1"
	layerType       = "application/vnd.nvke.helmfile.v1+gzip"
	maxArchiveBytes = 150 << 20
	entrypoint      = "helmfile.yaml"
)

var (
	chartPath  = regexp.MustCompile(`^charts/[a-zA-Z0-9][a-zA-Z0-9._-]*\.tgz$`)
	valuesPath = regexp.MustCompile(`^values/[a-zA-Z0-9][a-zA-Z0-9._-]*\.yaml$`)
)

// Descriptor identifies a pinned OCI manifest or an explicitly local archive.
type Descriptor struct {
	Repository   string // Registry and repository, without a tag or digest.
	Digest       string // SHA-256 of the manifest, or of LocalArchive for a local file.
	LocalArchive string
}

// Selection identifies the seed, management plane, or both bundles to stage.
type Selection struct {
	Seed            *Descriptor
	ManagementPlane *Descriptor
}

// SignerPolicy selects the trusted Cosign key and permitted local transports.
type SignerPolicy struct {
	PublicKey          string
	AllowUnsignedLocal bool
	OfflineKey         bool     // Verify a keyed signature without a public transparency log.
	PlainHTTP          []string // Exact registry hosts that may use plain HTTP.
}

// BundleSource opens repositories with the caller's credentials and transport policy.
type BundleSource struct {
	StagingParent  string // Parent directory for temporary bundle files. Empty uses the system temp directory.
	OpenRepository func(string) (oras.ReadOnlyTarget, error)
	Policy         SignerPolicy
}

// StagedBundle identifies the checked files available during WithStagedBundles.
type StagedBundle struct {
	Directory  string
	Entrypoint string
	Verified   bool
}

func (s BundleSource) download(ctx context.Context, d Descriptor) ([]byte, error) {
	pin := digest.Digest(d.Digest)
	if err := pin.Validate(); err != nil || pin.Algorithm() != digest.SHA256 {
		return nil, errors.New("expected a pinned SHA-256 digest")
	}
	if d.LocalArchive != "" {
		if !s.Policy.AllowUnsignedLocal || d.Repository != "" || !filepath.IsAbs(d.LocalArchive) {
			return nil, errors.New("unsigned input requires an explicit local archive and operator opt-in")
		}
		return readLocal(ctx, d.LocalArchive, pin)
	}
	ref, err := registry.ParseReference(d.Repository)
	if err != nil || ref.Reference != "" || s.OpenRepository == nil || s.Policy.PublicKey == "" {
		return nil, errors.New("signed input requires a bare OCI repository, a configured store and signer key")
	}
	store, err := s.OpenRepository(d.Repository)
	if err != nil {
		return nil, err
	}
	file, err := ocifile.Read(ctx, store, d.Digest, maxArchiveBytes)
	if err != nil {
		return nil, err
	}
	if file.Manifest.ArtifactType != artifactType || file.Manifest.Layers[0].MediaType != layerType {
		return nil, errors.New("expected an NVKE install artifact containing a Helmfile archive")
	}
	return file.Bytes, nil
}

func (s BundleSource) stage(ctx context.Context, parent, role string, d Descriptor, raw []byte, diagnostics io.Writer) (StagedBundle, error) {
	if d.LocalArchive == "" {
		if err := s.verifySignature(ctx, parent, d, diagnostics); err != nil {
			return StagedBundle{}, err
		}
	}
	dir := filepath.Join(parent, role)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return StagedBundle{}, err
	}
	if err := extract(ctx, raw, dir); err != nil {
		return StagedBundle{}, err
	}
	if err := verifyCharts(ctx, dir); err != nil {
		return StagedBundle{}, err
	}
	if d.LocalArchive != "" {
		fmt.Fprintf(diagnostics, "%s bundle %s is unsigned; install is unverified\n", role, d.Digest)
	}
	return StagedBundle{Directory: dir, Entrypoint: entrypoint, Verified: d.LocalArchive == ""}, nil
}

func extract(ctx context.Context, raw []byte, dir string) error {
	input := bytes.NewReader(raw)
	gz, err := gzip.NewReader(input)
	if err != nil {
		return err
	}
	defer gz.Close()
	gz.Multistream(false)
	// Bound the whole inflated stream, including tar headers and padding.
	limited := &io.LimitedReader{R: contextReader{ctx, gz}, N: (256 << 20) + 1}
	tr := tar.NewReader(limited)
	seen := map[string]bool{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(h.Name, "./")
		if h.Typeflag == tar.TypeDir {
			name = strings.TrimSuffix(name, "/")
		}
		if seen[name] || len(seen) >= 4096 {
			return fmt.Errorf("duplicate or excess archive member %q", h.Name)
		}
		seen[name] = true
		switch h.Typeflag {
		case tar.TypeDir:
			if name != "" && name != "." && name != "charts" && name != "values" {
				return fmt.Errorf("unexpected bundle directory %q", h.Name)
			}
			if h.Name == "/" {
				return errors.New("absolute archive root")
			}
		case tar.TypeReg:
			if name != entrypoint && name != "charts.sha256" && !chartPath.MatchString(name) && !valuesPath.MatchString(name) {
				return fmt.Errorf("unsupported bundle file %q", h.Name)
			}
			if !chartPath.MatchString(name) && h.Size > 1<<20 {
				return fmt.Errorf("bundle metadata %q exceeds 1 MiB", name)
			}
			dest := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			_, err = io.CopyN(f, tr, h.Size)
			if err := errors.Join(err, f.Close()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported type for archive member %q", h.Name)
		}
	}
	// Reading through EOF also verifies gzip's trailer. Tar permits zero padding.
	buf := make([]byte, 32<<10)
	for {
		n, err := limited.Read(buf)
		if len(bytes.Trim(buf[:n], "\x00")) != 0 {
			return errors.New("unexpected data after tar archive")
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	if limited.N == 0 || input.Len() != 0 {
		return errors.New("oversize or trailing bundle data")
	}
	return ctx.Err()
}

func readLocal(ctx context.Context, path string, pin digest.Digest) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > maxArchiveBytes {
		return nil, errors.New("local bundle must be a bounded regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(contextReader{ctx, f}, maxArchiveBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxArchiveBytes || digest.FromBytes(raw) != pin {
		return nil, errors.New("local bundle size or digest mismatch")
	}
	return raw, nil
}

func (s BundleSource) verifySignature(ctx context.Context, parent string, d Descriptor, diagnostics io.Writer) error {
	args := []string{"verify", "--key", s.Policy.PublicKey}
	if s.Policy.OfflineKey {
		// A keyed offline policy has no CA or public log. Supplying its empty
		// root keeps Cosign from initializing the public Sigstore trust store.
		root := filepath.Join(parent, "key-trusted-root.json")
		if err := os.WriteFile(root, []byte(`{"mediaType":"application/vnd.dev.sigstore.trustedroot+json;version=0.1","tlogs":[],"certificateAuthorities":[],"ctlogs":[],"timestampAuthorities":[]}`), 0o600); err != nil {
			return err
		}
		args = append(args, "--insecure-ignore-tlog", "--offline", "--trusted-root", root)
	}
	host, _, _ := strings.Cut(d.Repository, "/")
	if slices.Contains(s.Policy.PlainHTTP, host) {
		args = append(args, "--allow-http-registry")
	}
	subject := d.Repository + "@" + d.Digest
	cmd := exec.CommandContext(ctx, "cosign", append(args, subject)...)
	cmd.Stderr = diagnostics
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("verify signature for %s: %w", subject, errors.Join(ctx.Err(), err))
	}
	return nil
}

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
