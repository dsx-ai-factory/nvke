// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imageprovenance

import (
	"context"
	"errors"
	"sync"
	"time"
)

// Release is an authenticated NVKR release's disks.
type Release struct {
	Reference string
	Disks     []Disk
}

// Disk is one disk image in an authenticated release.
type Disk struct {
	Name         string
	OS           string
	Architecture string
	Format       string
	// PayloadDigest is the signed sha256 of the disk bytes, "sha256:<hex>".
	PayloadDigest string
}

// Authenticator authenticates an NVKR release by digest reference. It wraps
// shared.ErrImageRejected when a retry cannot change the answer.
type Authenticator interface {
	Authenticate(ctx context.Context, reference string) (Release, error)
}

// errAuthenticating is the retryable answer while a release's authentication
// runs.
var errAuthenticating = errors.New("release authentication is still running")

// releaseCache authenticates each release in the background and shares the
// result. Authentication takes minutes, longer than the pre-flight's
// deadline, so get never waits for it. A success is kept until the controller
// restarts: authenticity scope checks no revocation, and a release named by
// digest cannot change.
type releaseCache struct {
	auth    Authenticator
	timeout time.Duration
	retry   time.Duration
	now     func() time.Time
	slots   chan struct{}

	mu      sync.Mutex
	entries map[string]*releaseEntry
}

type releaseEntry struct {
	release   *Release
	err       error     // the last failure
	failed    time.Time // when it was recorded
	attempted bool
	running   bool // queued or authenticating
}

func newReleaseCache(auth Authenticator, timeout, retry time.Duration) *releaseCache {
	return &releaseCache{
		auth:    auth,
		timeout: timeout,
		retry:   retry,
		now:     time.Now,
		slots:   make(chan struct{}, maxAuthentications),
		entries: map[string]*releaseEntry{},
	}
}

// get returns the release's authenticated disks. Without them it starts an
// authentication, or reports the one running, and returns at once: an
// unfinished authentication is errAuthenticating, and a failure is reused
// until the retry interval passes.
func (c *releaseCache) get(ctx context.Context, reference string) (Release, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[reference]
	if entry == nil {
		entry = &releaseEntry{}
		c.entries[reference] = entry
	}
	switch {
	case entry.release != nil:
		return *entry.release, nil
	case entry.running:
		return Release{}, errAuthenticating
	case entry.attempted && c.now().Sub(entry.failed) < c.retry:
		return Release{}, entry.err
	}
	entry.attempted, entry.running = true, true
	go c.authenticate(context.WithoutCancel(ctx), reference, entry)
	return Release{}, errAuthenticating
}

func (c *releaseCache) authenticate(ctx context.Context, reference string, entry *releaseEntry) {
	c.slots <- struct{}{}
	defer func() { <-c.slots }()
	authCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	release, err := c.auth.Authenticate(authCtx, reference)

	c.mu.Lock()
	defer c.mu.Unlock()
	entry.running = false
	if err != nil {
		entry.err, entry.failed = err, c.now()
		return
	}
	entry.release, entry.err = &release, nil
}
