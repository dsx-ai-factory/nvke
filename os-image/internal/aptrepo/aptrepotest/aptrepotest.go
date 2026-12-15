// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package aptrepotest provides in-memory fakes of aptrepo.Engine and
// aptrepo.Signer for tests. Engine follows every rule on aptrepo.Engine.
// Neither type is safe for concurrent use.
package aptrepotest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/dsx-ai-factory/nvke/os-image/internal/aptrepo"
)

var (
	errAddAfterPublish = errors.New("aptrepotest: Add after Publish")
	errPublishTwice    = errors.New("aptrepotest: second Publish")
)

// Engine is a fake aptrepo.Engine that records what it is given. Only a
// Publish call uses it up.
//
// AddErr and PublishErr, when set, are returned unchanged before anything
// else happens, and use up nothing: Add then records nothing, and Publish
// leaves Published false and counts as no Publish call. No tool stands behind
// Engine, so it refuses no deb by itself: to stand in for a deb reprepro
// refuses, set AddErr to an error wrapping aptrepo.ErrInvalidInput.
type Engine struct {
	Suite aptrepo.Suite
	// Added holds, per component, the debs every successful Add added, in
	// call order.
	Added map[string][]aptrepo.Deb
	// Published is true once a Publish has succeeded.
	Published          bool
	AddErr, PublishErr error

	// publishCalled is set by the first Publish call that gets past
	// PublishErr, successful or not.
	publishCalled bool
}

var _ aptrepo.Engine = (*Engine)(nil)

// NewEngine returns an Engine for suite with nothing added.
func NewEngine(suite aptrepo.Suite) *Engine {
	return &Engine{Suite: suite, Added: map[string][]aptrepo.Deb{}}
}

// Add follows aptrepo.Engine's rules, after AddErr.
func (e *Engine) Add(_ context.Context, component string, debs ...aptrepo.Deb) error {
	if e.AddErr != nil {
		return e.AddErr
	}
	if e.publishCalled {
		return fmt.Errorf("adding to component %s: %w", component, errAddAfterPublish)
	}
	if !slices.Contains(e.Suite.Components, component) {
		return fmt.Errorf("%w: component %s is not one of %v", aptrepo.ErrInvalidInput, component, e.Suite.Components)
	}
	held := map[string][]aptrepo.Deb{}
	for _, d := range e.Added[component] {
		held[d.Package] = append(held[d.Package], d)
	}
	for _, d := range debs {
		if d.Architecture != "all" && !slices.Contains(e.Suite.Architectures, d.Architecture) {
			return fmt.Errorf("%w: %s: architecture %s is neither all nor one of %v",
				aptrepo.ErrInvalidInput, d.Path, d.Architecture, e.Suite.Architectures)
		}
		for _, prev := range held[d.Package] {
			if prev.Architecture == d.Architecture || prev.Architecture == "all" || d.Architecture == "all" {
				return fmt.Errorf("%w: %s (%s) and %s (%s) both hold package %s in component %s",
					aptrepo.ErrInvalidInput, prev.Path, prev.Architecture, d.Path, d.Architecture, d.Package, component)
			}
		}
		held[d.Package] = append(held[d.Package], d)
	}
	if len(debs) == 0 {
		return nil
	}
	if e.Added == nil {
		e.Added = map[string][]aptrepo.Deb{}
	}
	e.Added[component] = append(e.Added[component], debs...)
	return nil
}

// Publish follows aptrepo.Engine's rules, after PublishErr. The Release body
// it signs is "Codename: <codename>" followed by a newline.
func (e *Engine) Publish(ctx context.Context, signer aptrepo.Signer) error {
	if e.PublishErr != nil {
		return e.PublishErr
	}
	if e.publishCalled {
		return errPublishTwice
	}
	e.publishCalled = true
	if _, _, err := signer.Sign(ctx, []byte("Codename: "+e.Suite.Codename+"\n")); err != nil {
		return fmt.Errorf("signing the Release file: %w", err)
	}
	e.Published = true
	return nil
}

// Signer is a fake aptrepo.Signer. Its outputs are markers, not signatures.
type Signer struct {
	// Key is what PublicKey returns: marker bytes chosen by the caller, never
	// key material.
	Key []byte
	// Signed holds a copy of every release Sign was given, in call order,
	// including the calls that failed.
	Signed          [][]byte
	SignErr, KeyErr error
}

var _ aptrepo.Signer = (*Signer)(nil)

// Sign records a copy of release, then returns SignErr if set. Otherwise
// inRelease is "aptrepotest InRelease" and a newline followed by release, and
// releaseGPG is "aptrepotest Release.gpg" and a newline followed by release.
func (s *Signer) Sign(_ context.Context, release []byte) (inRelease, releaseGPG []byte, err error) {
	s.Signed = append(s.Signed, bytes.Clone(release))
	if s.SignErr != nil {
		return nil, nil, s.SignErr
	}
	return append([]byte("aptrepotest InRelease\n"), release...), append([]byte("aptrepotest Release.gpg\n"), release...), nil
}

// PublicKey returns KeyErr if set, else Key.
func (s *Signer) PublicKey(context.Context) ([]byte, error) {
	if s.KeyErr != nil {
		return nil, s.KeyErr
	}
	return s.Key, nil
}
