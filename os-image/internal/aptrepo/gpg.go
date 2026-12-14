// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package aptrepo

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

// gpgUID is the signing key's user ID: a name, with no e-mail address.
const gpgUID = "nvke-os local apt repository"

var errGPGClosed = errors.New("the gpg signer is closed")

// GPG is the Signer that drives gpg with a signing key of its own: a fresh
// ed25519 key with no passphrase and no expiry, in a GNUPGHOME that only it
// uses. The key is never written anywhere else, and Close removes it. A GPG is
// not safe for concurrent use.
type GPG struct {
	run    runner.Runner
	home   string
	closed bool
}

var _ Signer = (*GPG)(nil)

// NewGPG makes a GNUPGHOME of mode 0700 and generates the signing key in it.
// The home is a short name under /tmp rather than under os.TempDir(), which is
// long on macOS: gpg-agent puts its sockets in the home, and a Unix socket
// path is limited to about 100 bytes. On failure NewGPG removes the home and
// returns an error wrapping the cause. Close the GPG when done with it.
func NewGPG(ctx context.Context, run runner.Runner) (*GPG, error) {
	home, err := os.MkdirTemp("/tmp", "nvke-gpg-")
	if err != nil {
		return nil, fmt.Errorf("making the GNUPGHOME: %w", err)
	}
	g := &GPG{run: run, home: home}
	if _, err := g.gpg(ctx, nil, "--pinentry-mode", "loopback", "--passphrase", "",
		"--quick-generate-key", gpgUID, "ed25519", "sign", "never"); err != nil {
		return nil, errors.Join(fmt.Errorf("generating the signing key: %w", err), g.Close())
	}
	return g, nil
}

// Sign returns release clearsigned, for InRelease, and an ASCII-armored
// detached signature of release, for Release.gpg, both over SHA-512.
func (g *GPG) Sign(ctx context.Context, release []byte) (inRelease, releaseGPG []byte, err error) {
	if g.closed {
		return nil, nil, errGPGClosed
	}
	inRelease, err = g.gpg(ctx, release, "--digest-algo", "SHA512", "--clearsign", "--output", "-")
	if err != nil {
		return nil, nil, fmt.Errorf("clearsigning the Release file: %w", err)
	}
	releaseGPG, err = g.gpg(ctx, release, "--digest-algo", "SHA512", "--armor", "--detach-sign", "--output", "-")
	if err != nil {
		return nil, nil, fmt.Errorf("signing the Release file: %w", err)
	}
	return inRelease, releaseGPG, nil
}

// PublicKey returns the binary, unarmored, public key, as apt's Signed-By
// takes it.
func (g *GPG) PublicKey(ctx context.Context) ([]byte, error) {
	if g.closed {
		return nil, errGPGClosed
	}
	key, err := g.gpg(ctx, nil, "--export")
	if err != nil {
		return nil, fmt.Errorf("exporting the public key: %w", err)
	}
	if len(key) == 0 {
		return nil, errors.New("exporting the public key: gpg exported nothing")
	}
	return key, nil
}

// Close stops the home's gpg-agent and removes the home with the key. Sign
// and PublicKey refuse afterwards, and a second Close does nothing.
func (g *GPG) Close() error {
	if g.closed {
		return nil
	}
	g.closed = true
	var errs []error
	// Close has no ctx of its own, and gpgconf --kill returns promptly.
	if _, err := g.run.Run(context.Background(), runner.Cmd{Name: "gpgconf", Args: []string{"--kill", "gpg-agent"}, Env: g.env()}); err != nil {
		errs = append(errs, fmt.Errorf("stopping gpg-agent: %w", err))
	}
	if err := os.RemoveAll(g.home); err != nil {
		errs = append(errs, fmt.Errorf("removing the GNUPGHOME: %w", err))
	}
	return errors.Join(errs...)
}

// gpg runs gpg in batch mode on the home, with stdin as its input.
func (g *GPG) gpg(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	return g.run.Run(ctx, runner.Cmd{Name: "gpg", Args: append([]string{"--batch"}, args...), Env: g.env(), Stdin: stdin})
}

func (g *GPG) env() []string { return toolEnv("GNUPGHOME=" + g.home) }
