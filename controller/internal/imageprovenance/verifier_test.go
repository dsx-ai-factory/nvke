// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package imageprovenance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	internalv1 "github.com/dsx-ai-factory/nvke/controller/k8s-apis/v1"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
)

var testRelease = "ghcr.io/example/nvkr/releases@sha256:" + strings.Repeat("cd", 32)

// fakeAuthenticator returns a fixed answer, after release closes if set.
type fakeAuthenticator struct {
	result  Release
	err     error
	release chan struct{}
	calls   atomic.Int32
}

func (f *fakeAuthenticator) Authenticate(ctx context.Context, reference string) (Release, error) {
	f.calls.Add(1)
	if f.release != nil {
		select {
		case <-f.release:
		case <-ctx.Done():
			return Release{}, ctx.Err()
		}
	}
	if f.err != nil {
		return Release{}, f.err
	}
	result := f.result
	result.Reference = reference
	return result, nil
}

func signedRelease(disks ...Disk) *fakeAuthenticator {
	return &fakeAuthenticator{result: Release{Disks: disks}}
}

func amd64Disk(sha string) Disk {
	return Disk{Name: "nvke-node-image-amd64", OS: "linux", Architecture: "amd64", Format: "qcow2", PayloadDigest: "sha256:" + sha}
}

func testImage(release, script string) *internalv1.MachineImage {
	annotations := map[string]string{}
	if release != "" {
		annotations[keys.NVKRRelease.String()] = release
	}
	return &internalv1.MachineImage{
		ObjectMeta: metav1.ObjectMeta{Name: "nvke-node-image-amd64", Annotations: annotations},
		Spec: internalv1.MachineImageSpec{
			Architecture: "amd64",
			NICo:         internalv1.NICoBoot{IPXEScript: script},
		},
	}
}

func newTestVerifier(t *testing.T, auth Authenticator) *Verifier {
	t.Helper()
	v, err := New(Config{Authenticator: auth, Imagers: map[string][]string{"amd64": {testImager}}})
	require.NoError(t, err)
	return v
}

func TestVerifyImage(t *testing.T) {
	otherSHA := strings.Repeat("ef", 32)
	arm64Disk := Disk{Name: "nvke-node-image-arm64", OS: "linux", Architecture: "arm64", Format: "qcow2", PayloadDigest: "sha256:" + testSHA}
	tests := []struct {
		name         string
		auth         *fakeAuthenticator
		image        *internalv1.MachineImage
		wantErr      string
		wantRejected bool
		wantAuth     bool
	}{
		{
			name:     "signed disk for the image's architecture passes",
			auth:     signedRelease(amd64Disk(otherSHA), amd64Disk(testSHA)),
			image:    testImage(testRelease, renderedScript(testImager, testSHA)),
			wantAuth: true,
		},
		{
			name:         "no release annotation",
			auth:         signedRelease(amd64Disk(testSHA)),
			image:        testImage("", renderedScript(testImager, testSHA)),
			wantErr:      "nvke.nvidia.com/nvkr-release",
			wantRejected: true,
		},
		{
			name:         "release named by tag",
			auth:         signedRelease(amd64Disk(testSHA)),
			image:        testImage("ghcr.io/example/nvkr/releases:latest", renderedScript(testImager, testSHA)),
			wantErr:      "by sha256 digest",
			wantRejected: true,
		},
		{
			name:         "unconfigured imager",
			auth:         signedRelease(amd64Disk(testSHA)),
			image:        testImage(testRelease, renderedScript("https://evil.test/imager.efi", testSHA)),
			wantErr:      "not configured for amd64",
			wantRejected: true,
		},
		{
			name: "no imager for the architecture",
			auth: signedRelease(arm64Disk),
			image: func() *internalv1.MachineImage {
				image := testImage(testRelease, renderedScript(testImager, testSHA))
				image.Spec.Architecture = "arm64"
				return image
			}(),
			wantErr:      `architecture "arm64"`,
			wantRejected: true,
		},
		{
			name:         "script outside the renderer form",
			auth:         signedRelease(amd64Disk(testSHA)),
			image:        testImage(testRelease, "#!ipxe\nset url "+testImager+"\nchain ${url}\n"),
			wantErr:      "iPXE script",
			wantRejected: true,
		},
		{
			name:         "image_sha not signed by the release",
			auth:         signedRelease(amd64Disk(otherSHA)),
			image:        testImage(testRelease, renderedScript(testImager, testSHA)),
			wantErr:      "not the signed digest of any disk",
			wantRejected: true,
			wantAuth:     true,
		},
		{
			name:         "image_sha signed for another architecture",
			auth:         signedRelease(arm64Disk),
			image:        testImage(testRelease, renderedScript(testImager, testSHA)),
			wantErr:      "built for linux/arm64",
			wantRejected: true,
			wantAuth:     true,
		},
		{
			name:         "untrusted signer",
			auth:         &fakeAuthenticator{err: fmt.Errorf("%w: untrusted signer", shared.ErrImageRejected)},
			image:        testImage(testRelease, renderedScript(testImager, testSHA)),
			wantErr:      "untrusted signer",
			wantRejected: true,
			wantAuth:     true,
		},
		{
			name:     "registry unreachable stays retryable",
			auth:     &fakeAuthenticator{err: errors.New("dial tcp: i/o timeout")},
			image:    testImage(testRelease, renderedScript(testImager, testSHA)),
			wantErr:  "i/o timeout",
			wantAuth: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := verify(t, newTestVerifier(t, tt.auth), tt.image)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Equal(t, tt.wantRejected, errors.Is(err, shared.ErrImageRejected), "rejected")
			}
			assert.Equal(t, tt.wantAuth, tt.auth.calls.Load() > 0, "authenticated")
		})
	}
}

func TestVerifyImage_DoesNotWaitForAuthentication(t *testing.T) {
	auth := signedRelease(amd64Disk(testSHA))
	auth.release = make(chan struct{})
	v := newTestVerifier(t, auth)
	image := testImage(testRelease, renderedScript(testImager, testSHA))

	start := time.Now()
	err := v.VerifyImage(t.Context(), image)
	require.ErrorIs(t, err, errAuthenticating)
	require.NotErrorIs(t, err, shared.ErrImageRejected, "an unfinished authentication is retryable")
	assert.Less(t, time.Since(start), time.Second, "the pre-flight does not wait for nvkr")

	close(auth.release)
	require.NoError(t, verify(t, v, image))
	assert.Equal(t, int32(1), auth.calls.Load(), "the retry found the authentication the first attempt started")
}

func TestVerifyImage_ConcurrentCallersShareOneAuthentication(t *testing.T) {
	auth := signedRelease(amd64Disk(testSHA))
	auth.release = make(chan struct{})
	v := newTestVerifier(t, auth)
	image := testImage(testRelease, renderedScript(testImager, testSHA))

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() { errs[i] = v.VerifyImage(t.Context(), image) })
	}
	wg.Wait()
	for _, err := range errs {
		require.ErrorIs(t, err, errAuthenticating)
	}
	close(auth.release)
	require.NoError(t, verify(t, v, image))
	assert.Equal(t, int32(1), auth.calls.Load())
}

func TestReleaseCache(t *testing.T) {
	outage := errors.New("registry unavailable")
	rejected := fmt.Errorf("%w: untrusted signer", shared.ErrImageRejected)
	tests := []struct {
		name string
		// first is the first authentication's answer; later ones succeed.
		first     error
		advance   time.Duration
		wantErr   error // from the get after advance; nil for the release
		wantCalls int32
	}{
		{name: "a success is kept and never checked again", advance: 1000 * time.Hour, wantCalls: 1},
		{name: "a failure is reused until the retry interval", first: outage, advance: 30 * time.Second, wantErr: outage, wantCalls: 1},
		{name: "a rejection is reused until the retry interval", first: rejected, advance: 30 * time.Second, wantErr: shared.ErrImageRejected, wantCalls: 1},
		{name: "a failure is retried after the retry interval", first: outage, advance: 2 * time.Minute, wantErr: errAuthenticating, wantCalls: 2},
		{name: "a rejection is retried after the retry interval", first: rejected, advance: 2 * time.Minute, wantErr: errAuthenticating, wantCalls: 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			auth := &sequenceAuthenticator{errs: []error{tt.first}}
			cache := newReleaseCache(auth, time.Minute, failureRetry)
			clock := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
			cache.now = func() time.Time { return clock }

			_, err := cache.get(t.Context(), testRelease)
			require.ErrorIs(t, err, errAuthenticating, "the first get starts an authentication and does not wait")
			cache.settle(t, testRelease)
			clock = clock.Add(tt.advance)

			_, err = cache.get(t.Context(), testRelease)
			if tt.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tt.wantErr)
			}
			cache.settle(t, testRelease)
			assert.Equal(t, tt.wantCalls, auth.calls.Load())
			if errors.Is(tt.wantErr, errAuthenticating) {
				_, err = cache.get(t.Context(), testRelease)
				require.NoError(t, err, "the retried authentication succeeded")
			}
		})
	}
}

func TestReleaseCache_BoundsConcurrentAuthentications(t *testing.T) {
	auth := &gatedAuthenticator{release: make(chan struct{})}
	cache := newReleaseCache(auth, time.Minute, failureRetry)
	references := make([]string, 6)
	for i := range references {
		references[i] = fmt.Sprintf("ghcr.io/example/nvkr/releases-%d@sha256:%s", i, strings.Repeat("cd", 32))
		_, err := cache.get(t.Context(), references[i])
		require.ErrorIs(t, err, errAuthenticating)
	}
	require.Eventually(t, func() bool { return auth.active.Load() == maxAuthentications }, time.Second, time.Millisecond)
	assert.Never(t, func() bool { return auth.calls.Load() > maxAuthentications }, 100*time.Millisecond, 5*time.Millisecond)
	_, err := cache.get(t.Context(), references[5])
	require.ErrorIs(t, err, errAuthenticating, "a queued authentication counts as running")

	close(auth.release)
	for _, reference := range references {
		cache.settle(t, reference)
	}
	assert.Equal(t, int32(len(references)), auth.calls.Load())
	assert.Equal(t, int32(maxAuthentications), auth.peak.Load())
}

// gatedAuthenticator succeeds once release closes, recording how many
// authentications ran at once.
type gatedAuthenticator struct {
	release             chan struct{}
	calls, active, peak atomic.Int32
}

func (g *gatedAuthenticator) Authenticate(_ context.Context, reference string) (Release, error) {
	g.calls.Add(1)
	n := g.active.Add(1)
	defer g.active.Add(-1)
	for {
		peak := g.peak.Load()
		if n <= peak || g.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	<-g.release
	return Release{Reference: reference}, nil
}

// verify calls VerifyImage until the release's authentication has finished,
// as Temporal retries the pre-flight.
func verify(t *testing.T, v *Verifier, image *internalv1.MachineImage) error {
	t.Helper()
	var err error
	require.Eventually(t, func() bool {
		err = v.VerifyImage(t.Context(), image)
		return !errors.Is(err, errAuthenticating)
	}, 5*time.Second, time.Millisecond)
	return err
}

// sequenceAuthenticator answers with errs in order, then succeeds.
type sequenceAuthenticator struct {
	mu    sync.Mutex
	errs  []error
	calls atomic.Int32
}

func (s *sequenceAuthenticator) Authenticate(_ context.Context, reference string) (Release, error) {
	n := s.calls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if int(n) <= len(s.errs) && s.errs[n-1] != nil {
		return Release{}, s.errs[n-1]
	}
	return Release{Reference: reference}, nil
}

// settle waits until no authentication of reference is queued or running.
func (c *releaseCache) settle(t *testing.T, reference string) {
	t.Helper()
	require.Eventually(t, func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		entry := c.entries[reference]
		return entry == nil || !entry.running
	}, 5*time.Second, time.Millisecond)
}

func TestNew_RefusesAnIncompleteConfig(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{"no authenticator", Config{Imagers: map[string][]string{"amd64": {testImager}}}, "no release authenticator"},
		{"no imagers", Config{Authenticator: signedRelease()}, "no imager"},
		{"plain-HTTP imager", Config{Authenticator: signedRelease(), Imagers: map[string][]string{"amd64": {"http://boot.example.test/imager.efi"}}}, "https"},
		{"unknown architecture", Config{Authenticator: signedRelease(), Imagers: map[string][]string{"x86_64": {testImager}}}, "not amd64 or arm64"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.cfg)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}
