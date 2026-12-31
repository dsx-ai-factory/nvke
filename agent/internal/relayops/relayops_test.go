// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package relayops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/agent/internal/material"
	"github.com/dsx-ai-factory/nvke/agent/internal/material/materialtest"
	"github.com/dsx-ai-factory/nvke/agent/internal/sealing"
)

// memoryStore is a material.PKIStore in memory.
type memoryStore struct {
	bundle *material.Bundle
	writes int
}

func (s *memoryStore) Exists() (bool, error) { return s.bundle != nil, nil }

func (s *memoryStore) Read() (material.Bundle, error) {
	if s.bundle == nil {
		return material.Bundle{}, fmt.Errorf("reading ca.crt: %w", fs.ErrNotExist)
	}
	return *s.bundle, nil
}

func (s *memoryStore) Write(b *material.Bundle) error {
	if s.bundle != nil {
		return material.ErrExists
	}
	s.writes++
	clone := *b
	s.bundle = &clone
	return nil
}

// relay runs BeginReceive on the joiner, Export on the source and Install on
// the joiner, as the controller does.
func relay(t *testing.T, source *Exporter, joiner *Installer, clusterID uuid.UUID) error {
	t.Helper()
	ctx := context.Background()
	recipient, err := joiner.BeginReceive(ctx, clusterID)
	require.NoError(t, err)
	sealed, err := source.Export(ctx, recipient, clusterID)
	require.NoError(t, err)
	return joiner.Install(ctx, sealed, clusterID)
}

func TestExportInstallRoundTrip(t *testing.T) {
	bundle := materialtest.NewBundle(t, "")
	source, _ := New(&memoryStore{bundle: &bundle})
	joinerStore := &memoryStore{}
	_, joiner := New(joinerStore)

	require.NoError(t, relay(t, source, joiner, uuid.New()))

	require.NotNil(t, joinerStore.bundle)
	assert.Equal(t, bundle, *joinerStore.bundle)
}

func TestSealedExportIsNotPlaintext(t *testing.T) {
	bundle := materialtest.NewBundle(t, "")
	source, _ := New(&memoryStore{bundle: &bundle})
	_, joiner := New(&memoryStore{})
	clusterID := uuid.New()
	recipient, err := joiner.BeginReceive(context.Background(), clusterID)
	require.NoError(t, err)

	sealed, err := source.Export(context.Background(), recipient, clusterID)

	require.NoError(t, err)
	plaintext, err := bundle.Marshal()
	require.NoError(t, err)
	assert.NotContains(t, string(sealed.Payload), string(plaintext))
}

// A retry after a lost response is a new relay attempt: the first Install
// destroyed the one-time key. It finds the material on disk and compares it
// with the copy it opened.
func TestInstallRetryAfterLostResponse(t *testing.T) {
	bundle := materialtest.NewBundle(t, "")
	other := materialtest.NewBundle(t, "")
	source, _ := New(&memoryStore{bundle: &bundle})
	otherSource, _ := New(&memoryStore{bundle: &other})
	joinerStore := &memoryStore{}
	_, joiner := New(joinerStore)
	require.NoError(t, relay(t, source, joiner, uuid.New()))

	require.NoError(t, relay(t, source, joiner, uuid.New()), "the same material")

	err := relay(t, otherSource, joiner, uuid.New())
	require.ErrorIs(t, err, ErrRejected)
	require.ErrorIs(t, err, material.ErrMismatch)
	assert.Equal(t, 1, joinerStore.writes)
	assert.Equal(t, bundle, *joinerStore.bundle)
}

// Install claims only a copy that opens and passes its checks, and only
// before it writes. A refused claim writes nothing.
func TestInstallClaims(t *testing.T) {
	bundle := materialtest.NewBundle(t, "")
	mismatched := bundle
	mismatched.CAKey = materialtest.NewBundle(t, "").CAKey
	refused := errors.New("claimed by another cluster")
	tests := []struct {
		name      string
		source    material.Bundle
		claimErr  error
		wantClaim bool
		wantErr   error
	}{
		{name: "a good copy", source: bundle, wantClaim: true},
		{name: "a refused claim", source: bundle, claimErr: refused, wantClaim: true, wantErr: refused},
		{name: "a key that doesn't match its certificate", source: mismatched, wantErr: ErrRejected},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := &memoryStore{}
			_, joiner := New(store)
			clusterID := uuid.New()
			var claimed []uuid.UUID
			joiner.Claim = func(id uuid.UUID) error {
				claimed = append(claimed, id)
				return tc.claimErr
			}
			// Sealed here rather than exported, because Export refuses a bundle
			// whose keys don't match.
			plaintext, err := tc.source.Marshal()
			require.NoError(t, err)
			recipient, err := joiner.BeginReceive(ctx, clusterID)
			require.NoError(t, err)
			sealed, err := sealing.NewHPKE().Seal(ctx, plaintext, toSealingRecipient(recipient), clusterID)
			require.NoError(t, err)

			err = joiner.Install(ctx, Sealed(sealed), clusterID)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Zero(t, store.writes, "a failed install writes nothing")
			} else {
				require.NoError(t, err)
				assert.Equal(t, 1, store.writes)
			}
			if tc.wantClaim {
				assert.Equal(t, []uuid.UUID{clusterID}, claimed)
			} else {
				assert.Empty(t, claimed, "a copy that fails its checks claims nothing")
			}
		})
	}
}

func TestInstallFailures(t *testing.T) {
	bundle := materialtest.NewBundle(t, "")
	other := materialtest.NewBundle(t, "")
	ctx := context.Background()

	t.Run("no pending key", func(t *testing.T) {
		_, joiner := New(&memoryStore{})
		err := joiner.Install(ctx, Sealed{Payload: []byte{1, 2, 3}}, uuid.New())
		require.ErrorIs(t, err, ErrNoPendingKey)
	})
	t.Run("install naming another cluster", func(t *testing.T) {
		source, _ := New(&memoryStore{bundle: &bundle})
		_, joiner := New(&memoryStore{})
		recipient, err := joiner.BeginReceive(ctx, uuid.New())
		require.NoError(t, err)
		other := uuid.New()
		sealed, err := source.Export(ctx, recipient, other)
		require.NoError(t, err)

		err = joiner.Install(ctx, sealed, other)
		require.ErrorIs(t, err, ErrRejected)
	})
	t.Run("copy sealed for another cluster", func(t *testing.T) {
		source, _ := New(&memoryStore{bundle: &bundle})
		_, joiner := New(&memoryStore{})
		clusterID := uuid.New()
		recipient, err := joiner.BeginReceive(ctx, clusterID)
		require.NoError(t, err)
		sealed, err := source.Export(ctx, recipient, uuid.New())
		require.NoError(t, err)

		err = joiner.Install(ctx, sealed, clusterID)
		require.ErrorIs(t, err, ErrNoPendingKey)
	})
	t.Run("corrupted sealed copy", func(t *testing.T) {
		source, _ := New(&memoryStore{bundle: &bundle})
		joinerStore := &memoryStore{}
		_, joiner := New(joinerStore)
		clusterID := uuid.New()
		recipient, err := joiner.BeginReceive(ctx, clusterID)
		require.NoError(t, err)
		sealed, err := source.Export(ctx, recipient, clusterID)
		require.NoError(t, err)
		sealed.Payload[len(sealed.Payload)/2] ^= 0x01

		err = joiner.Install(ctx, sealed, clusterID)
		require.ErrorIs(t, err, ErrNoPendingKey)
		assert.Nil(t, joinerStore.bundle)
	})
	t.Run("key that doesn't match its certificate", func(t *testing.T) {
		mismatched := bundle
		mismatched.CAKey = other.CAKey
		plaintext, err := mismatched.Marshal()
		require.NoError(t, err)
		joinerStore := &memoryStore{}
		_, joiner := New(joinerStore)
		clusterID := uuid.New()
		recipient, err := joiner.BeginReceive(ctx, clusterID)
		require.NoError(t, err)
		sealed, err := sealing.NewHPKE().Seal(ctx, plaintext, toSealingRecipient(recipient), clusterID)
		require.NoError(t, err)

		err = joiner.Install(ctx, Sealed(sealed), clusterID)
		require.ErrorIs(t, err, ErrRejected)
		require.ErrorIs(t, err, material.ErrMismatch)
		assert.Nil(t, joinerStore.bundle)
	})
	t.Run("sealed copy that isn't a bundle", func(t *testing.T) {
		_, joiner := New(&memoryStore{})
		clusterID := uuid.New()
		recipient, err := joiner.BeginReceive(ctx, clusterID)
		require.NoError(t, err)
		sealed, err := sealing.NewHPKE().Seal(ctx, []byte("not a bundle"), toSealingRecipient(recipient), clusterID)
		require.NoError(t, err)
		err = joiner.Install(ctx, Sealed(sealed), clusterID)
		require.ErrorIs(t, err, ErrRejected)
		require.ErrorIs(t, err, material.ErrMalformed)
	})
}

func TestExportRejectsInvalidRecipient(t *testing.T) {
	bundle := materialtest.NewBundle(t, "")
	source, _ := New(&memoryStore{bundle: &bundle})
	_, joiner := New(&memoryStore{})
	clusterID := uuid.New()
	recipient, err := joiner.BeginReceive(context.Background(), clusterID)
	require.NoError(t, err)

	tests := map[string]Recipient{
		"with an attestation": {PublicKey: recipient.PublicKey, Attestation: []byte("quote")},
		"with no public key":  {},
	}
	for name, to := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := source.Export(context.Background(), to, clusterID)
			require.ErrorIs(t, err, ErrInvalidRequest)
		})
	}
}

func TestExportFromNodeWithoutMaterial(t *testing.T) {
	source, _ := New(&memoryStore{})
	_, joiner := New(&memoryStore{})
	clusterID := uuid.New()
	recipient, err := joiner.BeginReceive(context.Background(), clusterID)
	require.NoError(t, err)

	_, err = source.Export(context.Background(), recipient, clusterID)

	require.ErrorIs(t, err, ErrRejected)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

// failingStore is a memoryStore whose Exists or Read fails, as a PKI
// directory with an I/O error does.
type failingStore struct {
	memoryStore
	existsErr error
	readErr   error
}

func (s *failingStore) Exists() (bool, error) {
	if s.existsErr != nil {
		return false, s.existsErr
	}
	return s.memoryStore.Exists()
}

func (s *failingStore) Read() (material.Bundle, error) {
	if s.readErr != nil {
		return material.Bundle{}, s.readErr
	}
	return s.memoryStore.Read()
}

// A PKI directory that fails is no error kind: the agent maps it to Internal,
// so the controller retries the relay. Install writes nothing.
func TestStoreFailuresAreNotRejections(t *testing.T) {
	bundle := materialtest.NewBundle(t, "")
	errDisk := errors.New("input/output error")
	ctx := context.Background()

	tests := []struct {
		name string
		run  func(t *testing.T) (*failingStore, error)
	}{
		{
			name: "export when the PKI directory can't be read",
			run: func(t *testing.T) (*failingStore, error) {
				store := &failingStore{memoryStore: memoryStore{bundle: &bundle}, readErr: errDisk}
				source, _ := New(store)
				_, err := source.Export(ctx, Recipient{}, uuid.New())
				return store, err
			},
		},
		{
			name: "install when the check for existing material fails",
			run: func(t *testing.T) (*failingStore, error) {
				source, _ := New(&memoryStore{bundle: &bundle})
				store := &failingStore{existsErr: errDisk}
				_, joiner := New(store)
				return store, relay(t, source, joiner, uuid.New())
			},
		},
		{
			name: "install when the existing material can't be read",
			run: func(t *testing.T) (*failingStore, error) {
				source, _ := New(&memoryStore{bundle: &bundle})
				store := &failingStore{memoryStore: memoryStore{bundle: &bundle}, readErr: errDisk}
				_, joiner := New(store)
				return store, relay(t, source, joiner, uuid.New())
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			store, err := tc.run(t)

			require.ErrorIs(t, err, errDisk)
			for _, kind := range []error{ErrInvalidRequest, ErrNoPendingKey, ErrRejected} {
				assert.NotErrorIs(t, err, kind)
			}
			assert.Zero(t, store.writes)
		})
	}
}

// A source whose PKI directory holds an empty file, as a truncated write
// leaves it, sends nothing, and a retry of that source can't help.
func TestExportRejectsAnEmptyFile(t *testing.T) {
	truncated := materialtest.NewBundle(t, "")
	truncated.CAKey = nil
	source, _ := New(&memoryStore{bundle: &truncated})
	_, joiner := New(&memoryStore{})
	clusterID := uuid.New()
	recipient, err := joiner.BeginReceive(context.Background(), clusterID)
	require.NoError(t, err)

	sealed, err := source.Export(context.Background(), recipient, clusterID)

	require.ErrorIs(t, err, ErrRejected)
	require.ErrorIs(t, err, material.ErrMalformed)
	assert.Empty(t, sealed.Payload)
}

// A source whose key doesn't match its certificate sends nothing, so the
// controller moves to the next source.
func TestExportRejectsAMismatchedKey(t *testing.T) {
	mismatched := materialtest.NewBundle(t, "")
	mismatched.CAKey = materialtest.NewBundle(t, "").CAKey
	source, _ := New(&memoryStore{bundle: &mismatched})
	_, joiner := New(&memoryStore{})
	clusterID := uuid.New()
	recipient, err := joiner.BeginReceive(context.Background(), clusterID)
	require.NoError(t, err)

	sealed, err := source.Export(context.Background(), recipient, clusterID)

	require.ErrorIs(t, err, ErrRejected)
	require.ErrorIs(t, err, material.ErrMismatch)
	assert.Empty(t, sealed.Payload)
}

// Each entry point rejects the nil UUID as a cluster ID.
func TestInvalidRequests(t *testing.T) {
	bundle := materialtest.NewBundle(t, "")
	ctx := context.Background()

	tests := map[string]func() error{
		"begin with the nil cluster ID": func() error {
			_, joiner := New(&memoryStore{})
			_, err := joiner.BeginReceive(ctx, uuid.Nil)
			return err
		},
		"export with the nil cluster ID": func() error {
			source, joiner := New(&memoryStore{bundle: &bundle})
			recipient, err := joiner.BeginReceive(ctx, uuid.New())
			require.NoError(t, err)
			_, err = source.Export(ctx, recipient, uuid.Nil)
			return err
		},
		"install with the nil cluster ID": func() error {
			_, joiner := New(&memoryStore{})
			return joiner.Install(ctx, Sealed{Payload: []byte{1}}, uuid.Nil)
		},
	}
	for name, call := range tests {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, call(), ErrInvalidRequest)
		})
	}
}
