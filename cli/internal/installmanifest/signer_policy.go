// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// SignerPolicy selects the trusted Cosign key and permitted local transports.
type SignerPolicy struct {
	PublicKey          string
	AllowUnsignedLocal bool
	OfflineKey         bool     // Verify a keyed signature without a public transparency log.
	PlainHTTP          []string // Exact registry hosts that may use plain HTTP.
}

// emptyTrustedRoot is a Sigstore trusted root with no CA and no transparency log.
const emptyTrustedRoot = `{"mediaType":"application/vnd.dev.sigstore.trustedroot+json;version=0.1","tlogs":[],"certificateAuthorities":[],"ctlogs":[],"timestampAuthorities":[]}`

func (p SignerPolicy) verifySignature(ctx context.Context, root string, d BundleDescriptor, diagnostics io.Writer) error {
	args := []string{"verify", "--key", p.PublicKey}
	if p.OfflineKey {
		// A keyed offline policy has no CA or public log. Supplying its empty
		// root keeps Cosign from initializing the public Sigstore trust store.
		trustedRoot := filepath.Join(root, "key-trusted-root.json")
		if err := os.WriteFile(trustedRoot, []byte(emptyTrustedRoot), 0o600); err != nil {
			return err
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
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("verify signature for %s: %w", subject, errors.Join(ctx.Err(), err))
	}
	return nil
}
