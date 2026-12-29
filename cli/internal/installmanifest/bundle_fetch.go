// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package installmanifest fetches and verifies the bundles selected by a resolved install manifest.
package installmanifest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/opencontainers/go-digest"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/registry"

	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile"
	"github.com/dsx-ai-factory/nvke/cli/internal/ocifile"
)

const (
	artifactType    = "application/vnd.nvke.install.v1"
	maxArchiveBytes = 150 << 20 // 150 MiB. Bounds the bytes held in memory before the signature check.
)

// BundleType names a bundle of an install manifest by the cluster it is installed on.
type BundleType string

const (
	SeedBundle            BundleType = "seed"
	ManagementPlaneBundle BundleType = "management-plane"
)

// bundleTypes lists the bundle types in the order they are fetched.
var bundleTypes = []BundleType{SeedBundle, ManagementPlaneBundle}

// DeploymentTool names a deployment tool as an install manifest spells it.
type DeploymentTool string

// Helmfile deploys a bundle with the helmfile binary. It is the only supported deployment tool.
const Helmfile DeploymentTool = "helmfile"

// BundleDescriptor identifies a bundle by a pinned OCI manifest or by a local archive.
// Exactly one of Repository and LocalArchive is set.
type BundleDescriptor struct {
	Repository     string // Registry and repository, without a tag or digest.
	Digest         string // SHA-256 of the manifest, or of LocalArchive for a local file.
	LocalArchive   string // Absolute path of an unsigned archive.
	DeploymentTool DeploymentTool
}

// BundleFetcher downloads, verifies and unpacks bundles. OpenRepository carries the caller's credentials
// and transport policy for downloads only. Cosign checks signatures with its own registry client,
// which reads credentials from the Docker config.
type BundleFetcher struct {
	TempDir        string // Directory that holds the temporary bundle files. Empty uses the system temp directory.
	OpenRepository func(string) (oras.ReadOnlyTarget, error)
	Policy         SignerPolicy
}

// SignerPolicy holds the Cosign public key and the exceptions the operator allows.
type SignerPolicy struct {
	PublicKey          string // Passed to cosign verify --key.
	AllowUnsignedLocal bool   // Accept a local archive, which has no signature.
	OfflineKey         bool   // Verify a keyed signature without a public transparency log.
	// PlainHTTP lists the registry hosts that Cosign may reach over plain HTTP.
	// Cosign also falls back to plain HTTP for loopback and private addresses.
	PlainHTTP []string
}

// FetchedBundle is a bundle that was downloaded, checked and unpacked into Directory.
// Verified is false for an unsigned local archive.
// Components names what the bundle installs. A Helmfile bundle lists its release names.
type FetchedBundle struct {
	Directory  string
	Verified   bool
	Components []string
	tempDir    string // Holds Directory and the files of the signature check.
}

// Remove deletes the unpacked files of the bundle.
func (b FetchedBundle) Remove() error {
	return os.RemoveAll(b.tempDir)
}

// selectedBundle is one bundle on its way through FetchBundles.
type selectedBundle struct {
	bundleType BundleType
	descriptor BundleDescriptor
	archive    []byte
}

// FetchBundles downloads every bundle in selected, verifies the signature of each registry bundle
// and unpacks each bundle. It returns the fetched bundle of each type.
// The caller removes each one with Remove. diagnostics receives the output of Cosign and
// a warning for each unsigned bundle.
func (f BundleFetcher) FetchBundles(
	ctx context.Context,
	selected map[BundleType]BundleDescriptor,
	diagnostics io.Writer,
) (_ map[BundleType]FetchedBundle, err error) {
	if diagnostics == nil {
		return nil, errors.New("bundle fetch requires diagnostics")
	}
	// Reject every unusable descriptor before reading any bundle.
	bundles, err := f.checkSelection(selected)
	if err != nil {
		return nil, err
	}
	parent := f.TempDir
	if parent == "" {
		parent = os.TempDir()
	}
	parent, err = filepath.Abs(parent)
	if err != nil {
		return nil, fmt.Errorf("resolve bundle temporary directory: %w", err)
	}
	fetched := make(map[BundleType]FetchedBundle)
	// A failed fetch leaves no files.
	defer func() {
		if err != nil {
			for _, b := range fetched {
				err = errors.Join(err, b.Remove())
			}
		}
	}()

	// Download every bundle before trusting any of them.
	for i, b := range bundles {
		bundles[i].archive, err = f.download(ctx, b)
		if err != nil {
			return nil, fmt.Errorf("download %s bundle %s: %w", b.bundleType, b.descriptor.Digest, err)
		}
	}
	for _, b := range bundles {
		var bundle FetchedBundle
		bundle, err = f.verifyAndUnpack(ctx, parent, b, diagnostics)
		if err != nil {
			return nil, fmt.Errorf("verify and unpack %s bundle %s: %w", b.bundleType, b.descriptor.Digest, err)
		}
		fetched[b.bundleType] = bundle
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return fetched, nil
}

// CheckDescriptors rejects a selection that FetchBundles cannot fetch. It reads no bundle.
func (f BundleFetcher) CheckDescriptors(selected map[BundleType]BundleDescriptor) error {
	_, err := f.checkSelection(selected)
	return err
}

// checkSelection checks every descriptor in selected and returns the bundles in fetch order.
func (f BundleFetcher) checkSelection(selected map[BundleType]BundleDescriptor) ([]selectedBundle, error) {
	if len(selected) == 0 {
		return nil, errors.New("bundle fetch requires at least one selected bundle")
	}
	for _, bundleType := range slices.Sorted(maps.Keys(selected)) {
		if !slices.Contains(bundleTypes, bundleType) {
			return nil, fmt.Errorf("unknown bundle type %q, expected one of %q", bundleType, bundleTypes)
		}
	}
	var bundles []selectedBundle
	for _, bundleType := range bundleTypes {
		d, ok := selected[bundleType]
		if !ok {
			continue
		}
		if err := f.checkDescriptor(d); err != nil {
			return nil, fmt.Errorf("%s bundle %s: %w", bundleType, d.Digest, err)
		}
		bundles = append(bundles, selectedBundle{bundleType: bundleType, descriptor: d})
	}
	return bundles, nil
}

// checkDescriptor rejects a descriptor that cannot be fetched. It reads nothing.
func (f BundleFetcher) checkDescriptor(d BundleDescriptor) error {
	if d.DeploymentTool != Helmfile {
		return fmt.Errorf("unsupported deployment tool %q, expected %q", d.DeploymentTool, Helmfile)
	}
	pin := digest.Digest(d.Digest)
	if err := pin.Validate(); err != nil {
		return fmt.Errorf("expected a pinned SHA-256 digest: %w", err)
	}
	if pin.Algorithm() != digest.SHA256 {
		return fmt.Errorf("expected a pinned SHA-256 digest, got %s", pin.Algorithm())
	}
	// Exactly one source is set.
	switch {
	case d.Repository == "" && d.LocalArchive == "":
		return errors.New("expected a repository or a local archive, got neither")
	case d.Repository != "" && d.LocalArchive != "":
		return errors.New("expected a repository or a local archive, got both")
	}
	if d.LocalArchive != "" {
		if !filepath.IsAbs(d.LocalArchive) {
			return fmt.Errorf("local archive path %q must be absolute", d.LocalArchive)
		}
		if !f.Policy.AllowUnsignedLocal {
			return errors.New("a local archive is unsigned and requires operator opt-in")
		}
		return nil
	}
	ref, err := registry.ParseReference(d.Repository)
	if err != nil {
		return fmt.Errorf("repository %q must name a registry and repository: %w", d.Repository, err)
	}
	if ref.Registry+"/"+ref.Repository != d.Repository {
		return fmt.Errorf("repository %q must name a registry and repository without a tag or digest", d.Repository)
	}
	// Cosign reads a leading dash as an option.
	if strings.HasPrefix(ref.Registry, "-") {
		return fmt.Errorf("registry host %q must not start with a dash", ref.Registry)
	}
	// Cosign reads a host without a dot or a port as a Docker Hub namespace.
	if !strings.ContainsAny(ref.Registry, ".:") {
		return fmt.Errorf("registry host %q must contain a dot or a port", ref.Registry)
	}
	if f.Policy.PublicKey == "" {
		return errors.New("a signed bundle requires the operator's Cosign public key")
	}
	if f.OpenRepository == nil {
		return errors.New("a signed bundle requires a repository opener")
	}
	return nil
}

func (f BundleFetcher) download(ctx context.Context, b selectedBundle) ([]byte, error) {
	d := b.descriptor
	if d.LocalArchive != "" {
		return readLocalArchive(ctx, d.LocalArchive, digest.Digest(d.Digest))
	}
	store, err := f.OpenRepository(d.Repository)
	if err != nil {
		return nil, fmt.Errorf("open repository %s: %w", d.Repository, err)
	}
	file, err := ocifile.Read(ctx, store, d.Digest, maxArchiveBytes)
	if err != nil {
		return nil, fmt.Errorf("read bundle from %s: %w", d.Repository, err)
	}
	if got, layer := file.Manifest.ArtifactType, file.Manifest.Layers[0].MediaType; got != artifactType || layer != helmfile.BundleMediaType {
		return nil, fmt.Errorf("expected artifact type %s with a %s layer, got %s with a %s layer", artifactType, helmfile.BundleMediaType, got, layer)
	}
	return file.Bytes, nil
}

func readLocalArchive(ctx context.Context, path string, pin digest.Digest) ([]byte, error) {
	// O_NONBLOCK keeps a FIFO without a writer from blocking the open.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open local bundle: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect local bundle: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() > maxArchiveBytes {
		return nil, fmt.Errorf("local bundle must be a regular file of at most %d MiB", maxArchiveBytes>>20)
	}
	raw, err := io.ReadAll(io.LimitReader(contextReader{ctx, f}, maxArchiveBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read local bundle: %w", err)
	}
	if len(raw) > maxArchiveBytes {
		return nil, fmt.Errorf("local bundle exceeds %d MiB", maxArchiveBytes>>20)
	}
	if got := digest.FromBytes(raw); got != pin {
		return nil, fmt.Errorf("local bundle digest is %s, expected %s", got, pin)
	}
	return raw, nil
}

func (f BundleFetcher) verifyAndUnpack(ctx context.Context, parent string, b selectedBundle, diagnostics io.Writer) (_ FetchedBundle, err error) {
	root, err := os.MkdirTemp(parent, "nvke-bundle-")
	if err != nil {
		return FetchedBundle{}, fmt.Errorf("create bundle temporary directory: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(root))
		}
	}()
	d := b.descriptor
	signed := d.LocalArchive == ""
	if signed {
		if err := f.Policy.verifySignature(ctx, root, d, diagnostics); err != nil {
			return FetchedBundle{}, err
		}
	}
	dir := filepath.Join(root, string(b.bundleType))
	components, err := helmfile.Unpack(ctx, b.archive, dir)
	if err != nil {
		return FetchedBundle{}, err
	}
	if !signed {
		fmt.Fprintf(diagnostics, "%s bundle %s is unsigned; install is unverified\n", b.bundleType, d.Digest)
	}
	return FetchedBundle{Directory: dir, Verified: signed, Components: components, tempDir: root}, nil
}

// emptyTrustedRoot is a Sigstore trusted root with no CA and no transparency log.
const emptyTrustedRoot = `{"mediaType":"application/vnd.dev.sigstore.trustedroot+json;version=0.1","tlogs":[],"certificateAuthorities":[],"ctlogs":[],"timestampAuthorities":[]}`

func (p SignerPolicy) verifySignature(ctx context.Context, root string, d BundleDescriptor, diagnostics io.Writer) error {
	args := []string{"verify", "--key", p.PublicKey}
	if p.OfflineKey {
		// An empty trusted root keeps Cosign from initializing the public Sigstore trust store.
		trustedRoot := filepath.Join(root, "key-trusted-root.json")
		if err := os.WriteFile(trustedRoot, []byte(emptyTrustedRoot), 0o600); err != nil {
			return fmt.Errorf("write Cosign trusted root: %w", err)
		}
		args = append(args, "--insecure-ignore-tlog", "--offline", "--trusted-root", trustedRoot)
	}
	host, _, _ := strings.Cut(d.Repository, "/")
	if slices.Contains(p.PlainHTTP, host) {
		args = append(args, "--allow-http-registry")
	}
	subject := d.Repository + "@" + d.Digest
	cmd := exec.CommandContext(ctx, "cosign", append(args, subject)...)
	cmd.Stderr = diagnostics
	// A process that keeps the output open must not hold a cancelled check.
	cmd.WaitDelay = time.Second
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
