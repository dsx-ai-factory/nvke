// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testPlaintext = []byte("shared material bundle")

// fakeClock is an injected clock that tests advance by hand.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newHPKEProtectorAt returns an hpkeProtector that reads time from clock.
func newHPKEProtectorAt(clock *fakeClock) *hpkeProtector {
	p := newHPKEProtector()
	p.now = clock.Now
	return p
}

// beginAndSeal runs Begin on p for clusterID, then seals testPlaintext to the
// returned Recipient.
func beginAndSeal(t *testing.T, p *hpkeProtector, clusterID uuid.UUID) Sealed {
	t.Helper()
	ctx := context.Background()
	recipient, err := p.Begin(ctx, clusterID)
	require.NoError(t, err)
	sealed, err := p.Seal(ctx, testPlaintext, recipient, clusterID)
	require.NoError(t, err)
	return sealed
}

func TestHPKESealOpenRoundTrip(t *testing.T) {
	ctx := context.Background()
	p := newHPKEProtector()
	clusterID := uuid.New()

	recipient, err := p.Begin(ctx, clusterID)
	require.NoError(t, err)
	assert.Len(t, recipient.PublicKey, 1568+97, "an ML-KEM-1024 encapsulation key and an uncompressed P-384 point")
	assert.Empty(t, recipient.Attestation)

	sealed, err := p.Seal(ctx, testPlaintext, recipient, clusterID)
	require.NoError(t, err)
	assert.Equal(t, payloadVersion1, sealed.Payload[0])
	assert.NotContains(t, string(sealed.Payload), string(testPlaintext))

	got, err := p.Open(ctx, sealed, clusterID)
	require.NoError(t, err)
	assert.Equal(t, testPlaintext, got)
}

func TestHPKEOpenFailsForAnotherCluster(t *testing.T) {
	ctx := context.Background()
	p := newHPKEProtector()
	clusterID := uuid.New()
	sealed := beginAndSeal(t, p, clusterID)

	_, err := p.Open(ctx, sealed, uuid.New())
	require.ErrorIs(t, err, ErrClusterMismatch)

	_, err = p.Open(ctx, sealed, clusterID)
	require.ErrorIs(t, err, ErrNoPendingKey, "the rejected Open destroyed the key")
}

// TestHPKEOpenRejectsACopySealedForAnotherCluster seals for another cluster,
// as a source holding another cluster's material would. The copy decrypts
// under its own cluster ID, so only the cluster ID that Begin recorded stops
// it.
func TestHPKEOpenRejectsACopySealedForAnotherCluster(t *testing.T) {
	ctx := context.Background()
	p := newHPKEProtector()
	clusterID := uuid.New()
	recipient, err := p.Begin(ctx, clusterID)
	require.NoError(t, err)

	other := uuid.New()
	sealed, err := p.Seal(ctx, testPlaintext, recipient, other)
	require.NoError(t, err)

	_, err = p.Open(ctx, sealed, other)
	require.ErrorIs(t, err, ErrClusterMismatch)
}

// TestHPKEOpenOfALateCopyAsksForANewBegin opens a copy sealed to a key that a
// newer Begin replaced, as a late Install from an earlier attempt would. It
// fails with ErrNoPendingKey, so the caller starts over with a new Begin.
func TestHPKEOpenOfALateCopyAsksForANewBegin(t *testing.T) {
	ctx := context.Background()
	p := newHPKEProtector()
	clusterID := uuid.New()
	late := beginAndSeal(t, p, clusterID)
	current := beginAndSeal(t, p, clusterID)

	_, err := p.Open(ctx, late, clusterID)
	require.ErrorIs(t, err, ErrNoPendingKey)

	_, err = p.Open(ctx, current, clusterID)
	require.ErrorIs(t, err, ErrNoPendingKey, "the failed Open destroyed the key")

	retried := beginAndSeal(t, p, clusterID)
	got, err := p.Open(ctx, retried, clusterID)
	require.NoError(t, err)
	assert.Equal(t, testPlaintext, got)
}

func TestHPKESecondOpenFails(t *testing.T) {
	ctx := context.Background()
	p := newHPKEProtector()
	clusterID := uuid.New()
	sealed := beginAndSeal(t, p, clusterID)

	_, err := p.Open(ctx, sealed, clusterID)
	require.NoError(t, err)

	_, err = p.Open(ctx, sealed, clusterID)
	require.ErrorIs(t, err, ErrNoPendingKey)
}

func TestHPKEOpenWithoutBegin(t *testing.T) {
	_, err := newHPKEProtector().Open(context.Background(), Sealed{Payload: []byte{payloadVersion1}}, uuid.New())
	require.ErrorIs(t, err, ErrNoPendingKey)
}

func TestHPKEPendingKeyExpires(t *testing.T) {
	tests := []struct {
		name    string
		elapsed time.Duration
		wantErr error
	}{
		{name: "just before the TTL", elapsed: PendingKeyTTL - time.Second},
		{name: "at the TTL", elapsed: PendingKeyTTL, wantErr: ErrNoPendingKey},
		{name: "after the TTL", elapsed: PendingKeyTTL + time.Minute, wantErr: ErrNoPendingKey},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clock := newFakeClock()
			p := newHPKEProtectorAt(clock)
			clusterID := uuid.New()
			sealed := beginAndSeal(t, p, clusterID)

			clock.Advance(tt.elapsed)
			got, err := p.Open(context.Background(), sealed, clusterID)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, testPlaintext, got)
		})
	}
}

// TestHPKENewerKeyTTLRunsFromItsOwnBegin checks that a newer Begin's key opens
// for PendingKeyTTL after that Begin, not after the replaced key's.
func TestHPKENewerKeyTTLRunsFromItsOwnBegin(t *testing.T) {
	clock := newFakeClock()
	p := newHPKEProtectorAt(clock)
	clusterID := uuid.New()
	beginAndSeal(t, p, clusterID)

	clock.Advance(PendingKeyTTL - time.Minute)
	sealed := beginAndSeal(t, p, clusterID)

	clock.Advance(2 * time.Minute)
	got, err := p.Open(context.Background(), sealed, clusterID)
	require.NoError(t, err)
	assert.Equal(t, testPlaintext, got)
}

func TestHPKESealRejectsRecipient(t *testing.T) {
	ctx := context.Background()
	p := newHPKEProtector()
	clusterID := uuid.New()
	recipient, err := p.Begin(ctx, clusterID)
	require.NoError(t, err)

	tests := []struct {
		name      string
		recipient Recipient
	}{
		{
			name:      "with an attestation",
			recipient: Recipient{PublicKey: recipient.PublicKey, Attestation: []byte("tpm2 attestation")},
		},
		{
			name:      "with no public key",
			recipient: Recipient{},
		},
		{
			name:      "with a public key that isn't an MLKEM1024-P384 key",
			recipient: Recipient{PublicKey: make([]byte, 65)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := p.Seal(ctx, testPlaintext, tt.recipient, clusterID)
			require.ErrorIs(t, err, ErrInvalidRecipient)
		})
	}
}

func TestHPKEOpenOfAnUnreadableCopyAsksForANewBegin(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(payload []byte) []byte
	}{
		{name: "empty", mutate: func([]byte) []byte { return nil }},
		{name: "unknown version", mutate: func(p []byte) []byte { p[0] = 2; return p }},
		{name: "truncated", mutate: func(p []byte) []byte { return p[:10] }},
		{name: "altered ciphertext", mutate: func(p []byte) []byte { p[len(p)-1] ^= 1; return p }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := newHPKEProtector()
			clusterID := uuid.New()
			sealed := beginAndSeal(t, p, clusterID)

			_, err := p.Open(context.Background(), Sealed{Payload: tt.mutate(sealed.Payload)}, clusterID)
			require.ErrorIs(t, err, ErrNoPendingKey)
		})
	}
}

func TestHPKERejectsTheNilClusterID(t *testing.T) {
	ctx := context.Background()
	p := newHPKEProtector()
	clusterID := uuid.New()
	sealed := beginAndSeal(t, p, clusterID)

	_, err := p.Begin(ctx, uuid.Nil)
	require.ErrorIs(t, err, ErrInvalidClusterID)
	_, err = p.Seal(ctx, testPlaintext, Recipient{PublicKey: make([]byte, 65)}, uuid.Nil)
	require.ErrorIs(t, err, ErrInvalidClusterID)
	_, err = p.Open(ctx, sealed, uuid.Nil)
	require.ErrorIs(t, err, ErrInvalidClusterID)

	// The rejected Begin and Open leave the pending key in place.
	got, err := p.Open(ctx, sealed, clusterID)
	require.NoError(t, err)
	assert.Equal(t, testPlaintext, got)
}

func TestFactoryRejectsUnspecifiedProtection(t *testing.T) {
	f := NewFactory()
	for _, p := range []Protection{ProtectionUnspecified, Protection(99)} {
		_, err := f.Sealer(p)
		require.ErrorIs(t, err, ErrUnspecifiedProtection)
		_, err = f.Receiver(p)
		require.ErrorIs(t, err, ErrUnspecifiedProtection)
	}
}

func TestFactoryReturnsOneProtectorPerProtection(t *testing.T) {
	ctx := context.Background()
	f := NewFactory()

	sealer, err := f.Sealer(ProtectionSealed)
	require.NoError(t, err)
	assert.IsType(t, &hpkeProtector{}, sealer)

	// Begin and Open on Receivers fetched separately share the pending key.
	clusterID := uuid.New()
	begin, err := f.Receiver(ProtectionSealed)
	require.NoError(t, err)
	recipient, err := begin.Begin(ctx, clusterID)
	require.NoError(t, err)
	sealed, err := sealer.Seal(ctx, testPlaintext, recipient, clusterID)
	require.NoError(t, err)

	open, err := f.Receiver(ProtectionSealed)
	require.NoError(t, err)
	got, err := open.Open(ctx, sealed, clusterID)
	require.NoError(t, err)
	assert.Equal(t, testPlaintext, got)
}

func TestHPKEConcurrentBeginAndOpen(t *testing.T) {
	ctx := context.Background()
	p := newHPKEProtector()
	clusterID := uuid.New()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			recipient, err := p.Begin(ctx, clusterID)
			if !assert.NoError(t, err) {
				return
			}
			sealed, err := p.Seal(ctx, testPlaintext, recipient, clusterID)
			if !assert.NoError(t, err) {
				return
			}
			// Another goroutine's Begin may have replaced the key.
			got, err := p.Open(ctx, sealed, clusterID)
			if err != nil {
				assert.ErrorIs(t, err, ErrNoPendingKey)
				return
			}
			assert.Equal(t, testPlaintext, got)
		})
	}
	wg.Wait()
}

func TestInfoIsCanonical(t *testing.T) {
	clusterID := uuid.New()
	got := info(clusterID)
	assert.Len(t, got, len(infoLabel)+1+16)
	assert.LessOrEqual(t, len(got), 64, "RFC 9180 section 7.2.1")
	assert.Equal(t, got, info(clusterID))
	assert.NotEqual(t, got, info(uuid.New()))
}
