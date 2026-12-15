// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package aptrepo is the seam between nvke-os and the engine that builds a
// signed apt repository from local .deb files. An Engine collects debs into the
// components of one Suite and publishes the suite once, signed by a Signer.
// Reprepro and GPG implement them by driving reprepro and gpg. Package
// aptrepotest holds fakes of both interfaces; the rules on Engine hold for
// every implementation, and one shared test table pins them all but a deb the
// tool refuses, since the fake has no tool.
package aptrepo

import (
	"context"
	"errors"
)

// ErrInvalidInput is the one input error: an Add that the rules on Engine
// refuse because of its arguments, or because the tool behind the engine
// refuses one of its debs. Every other error from an Engine or a Signer is a
// failure of the engine, the signer or the host.
var ErrInvalidInput = errors.New("invalid apt repository input")

// Suite is the one distribution an Engine builds.
type Suite struct {
	Codename      string
	Architectures []string
	Components    []string
}

// Deb is one .deb file and the control fields the caller read from it with
// dpkg-deb. An Engine does not check them against the file.
type Deb struct {
	Path, Package, Version, Architecture string
}

// Signer signs a repository's Release file.
type Signer interface {
	// Sign returns the clearsigned InRelease and the detached Release.gpg
	// signature for release.
	Sign(ctx context.Context, release []byte) (inRelease, releaseGPG []byte, err error)
	// PublicKey returns the key that verifies the signatures, for the
	// repository's users to trust.
	PublicKey(ctx context.Context) ([]byte, error)
}

// Engine builds one signed apt repository for one Suite. It is used once: any
// number of Add calls, then one Publish. Any Publish call, successful or not,
// uses the engine up. An implementation may document other ways it is used
// up, such as an Add that fails with an error that does not wrap
// ErrInvalidInput, since what it holds is then unknown, or closing it.
type Engine interface {
	// Add puts debs into component. The rules, first match wins:
	//
	//   - Add on a used-up engine is an error that does not wrap
	//     ErrInvalidInput, whatever its arguments.
	//   - These are errors wrapping ErrInvalidInput, checked for the whole
	//     call before any deb is added: a component not in Suite.Components; a
	//     deb whose Architecture is neither one of Suite.Architectures nor
	//     "all"; and a deb that clashes with one the component already holds,
	//     from an earlier Add or from earlier in the same call, with an error
	//     naming both Paths. Two debs clash when they have the same Package and
	//     the same Architecture, or the same Package and either Architecture is
	//     "all", since an "all" deb serves every architecture. Builds of one
	//     Package for two different architectures do not clash.
	//   - A deb that the tool behind the engine refuses to add is an error
	//     wrapping ErrInvalidInput that names the deb's Path.
	//
	// A failed Add adds nothing. The same deb may go into two components. Add
	// with no debs checks the component and adds nothing. Nothing else wraps
	// ErrInvalidInput. The engine itself does not check Path or Version, or
	// that a Deb's fields match its file; its tool may refuse such a deb.
	Add(ctx context.Context, component string, debs ...Deb) error
	// Publish writes the repository and signs it. Publish on a used-up engine,
	// a second Publish among them, is an error that does not wrap
	// ErrInvalidInput, and it does not call Sign. Otherwise Publish calls
	// signer.Sign exactly once, with the suite's Release file, which holds the
	// line "Codename: <codename>".
	// When Sign fails, Publish returns an error wrapping the signer's error.
	Publish(ctx context.Context, signer Signer) error
}
