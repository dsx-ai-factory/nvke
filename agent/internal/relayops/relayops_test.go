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
func relay(t *testing.T, source *Exporter, joiner *Installer, clusterID uuid.UUID, p Protection) error {
	t.Helper()
	ctx := context.Background()
	recipient, err := joiner.BeginReceive(ctx, clusterID, p)
	require.NoError(t, err)
	sealed, err := source.Export(ctx, recipient, clusterID, p)
	require.NoError(t, err)
	return joiner.Install(ctx, sealed, clusterID, p)
}

func TestExportInstallRoundTrip(t *testing.T) {
	bundle := materialtest.NewBundle(t, "")
	source, _ := New(&memoryStore{bundle: &bundle})
	joinerStore := &memoryStore{}
	_, joiner := New(joinerStore)

	require.NoError(t, relay(t, source, joiner, uuid.New(), ProtectionSealed))

	require.NotNil(t, joinerStore.bundle)
	assert.Equal(t, bundle, *joinerStore.bundle)
}

func TestSealedExportIsNotPlaintext(t *testing.T) {
	bundle := materialtest.NewBundle(t, "")
	source, _ := New(&memoryStore{bundle: &bundle})
	_, joiner := New(&memoryStore{})
	clusterID := uuid.New()
	recipient, err := joiner.BeginReceive(context.Background(), clusterID, ProtectionSealed)
	require.NoError(t, err)

	sealed, err := source.Export(context.Background(), recipient, clusterID, ProtectionSealed)

	require.NoError(t, err)
	plaintext, err := bundle.Marshal()
	require.NoError(t, err)
	assert.NotContains(t, string(sealed.Payload), string(bundle.CAKey))
	assert.NotEqual(t, plaintext, sealed.Payload)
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
	require.NoError(t, relay(t, source, joiner, uuid.New(), ProtectionSealed))

	require.NoError(t, relay(t, source, joiner, uuid.New(), ProtectionSealed), "the same material")

	err := relay(t, otherSource, joiner, uuid.New(), ProtectionSealed)
	require.ErrorIs(t, err, ErrRejected)
	require.ErrorIs(t, err, material.ErrMismatch)
	assert.Equal(t, 1, joinerStore.writes)
	assert.Equal(t, bundle, *joinerStore.bundle)
}

func TestInstallFailures(t *testing.T) {
	bundle := materialtest.NewBundle(t, "")
	other := materialtest.NewBundle(t, "")
	ctx := context.Background()

	t.Run("no pending key", func(t *testing.T) {
		_, joiner := New(&memoryStore{})
		err := joiner.Install(ctx, Sealed{Payload: []byte{1, 2, 3}}, uuid.New(), ProtectionSealed)
		require.ErrorIs(t, err, ErrNoPendingKey)
	})
	t.Run("install naming another cluster", func(t *testing.T) {
		source, _ := New(&memoryStore{bundle: &bundle})
		_, joiner := New(&memoryStore{})
		recipient, err := joiner.BeginReceive(ctx, uuid.New(), ProtectionSealed)
		require.NoError(t, err)
		other := uuid.New()
		sealed, err := source.Export(ctx, recipient, other, ProtectionSealed)
		require.NoError(t, err)

		err = joiner.Install(ctx, sealed, other, ProtectionSealed)
		require.ErrorIs(t, err, ErrRejected)
	})
	t.Run("copy sealed for another cluster", func(t *testing.T) {
		source, _ := New(&memoryStore{bundle: &bundle})
		_, joiner := New(&memoryStore{})
		clusterID := uuid.New()
		recipient, err := joiner.BeginReceive(ctx, clusterID, ProtectionSealed)
		require.NoError(t, err)
		sealed, err := source.Export(ctx, recipient, uuid.New(), ProtectionSealed)
		require.NoError(t, err)

		err = joiner.Install(ctx, sealed, clusterID, ProtectionSealed)
		require.ErrorIs(t, err, ErrNoPendingKey)
	})
	t.Run("corrupted sealed copy", func(t *testing.T) {
		source, _ := New(&memoryStore{bundle: &bundle})
		joinerStore := &memoryStore{}
		_, joiner := New(joinerStore)
		clusterID := uuid.New()
		recipient, err := joiner.BeginReceive(ctx, clusterID, ProtectionSealed)
		require.NoError(t, err)
		sealed, err := source.Export(ctx, recipient, clusterID, ProtectionSealed)
		require.NoError(t, err)
		sealed.Payload[len(sealed.Payload)/2] ^= 0x01

		err = joiner.Install(ctx, sealed, clusterID, ProtectionSealed)
		require.ErrorIs(t, err, ErrNoPendingKey)
		assert.Nil(t, joinerStore.bundle)
	})
	t.Run("key that doesn't match its certificate", func(t *testing.T) {
		mismatched := bundle
		mismatched.CAKey = other.CAKey
		source, _ := New(&memoryStore{bundle: &mismatched})
		joinerStore := &memoryStore{}
		_, joiner := New(joinerStore)
		err := relay(t, source, joiner, uuid.New(), ProtectionSealed)
		require.ErrorIs(t, err, ErrRejected)
		require.ErrorIs(t, err, material.ErrMismatch)
		assert.Nil(t, joinerStore.bundle)
	})
	t.Run("sealed copy that isn't a bundle", func(t *testing.T) {
		_, joiner := New(&memoryStore{})
		clusterID := uuid.New()
		recipient, err := joiner.BeginReceive(ctx, clusterID, ProtectionSealed)
		require.NoError(t, err)
		sealer, err := sealing.NewFactory().Sealer(sealing.ProtectionSealed)
		require.NoError(t, err)
		sealed, err := sealer.Seal(ctx, []byte("not a bundle"), toSealingRecipient(recipient), clusterID)
		require.NoError(t, err)
		err = joiner.Install(ctx, Sealed(sealed), clusterID, ProtectionSealed)
		require.ErrorIs(t, err, ErrRejected)
		require.ErrorIs(t, err, material.ErrMalformed)
	})
	t.Run("unspecified protection", func(t *testing.T) {
		_, joiner := New(&memoryStore{})
		err := joiner.Install(ctx, Sealed{}, uuid.New(), ProtectionUnspecified)
		require.ErrorIs(t, err, ErrInvalidRequest)
	})
}

func TestExportRejectsInvalidRecipient(t *testing.T) {
	bundle := materialtest.NewBundle(t, "")
	source, _ := New(&memoryStore{bundle: &bundle})
	_, joiner := New(&memoryStore{})
	clusterID := uuid.New()
	recipient, err := joiner.BeginReceive(context.Background(), clusterID, ProtectionSealed)
	require.NoError(t, err)

	tests := map[string]struct {
		recipient  Recipient
		protection Protection
	}{
		"sealed with an attestation": {Recipient{PublicKey: recipient.PublicKey, Attestation: []byte("quote")}, ProtectionSealed},
		"sealed with no public key":  {Recipient{}, ProtectionSealed},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := source.Export(context.Background(), tc.recipient, clusterID, tc.protection)
			require.ErrorIs(t, err, ErrInvalidRequest)
		})
	}
}

func TestExportFromNodeWithoutMaterial(t *testing.T) {
	source, _ := New(&memoryStore{})
	_, joiner := New(&memoryStore{})
	clusterID := uuid.New()
	recipient, err := joiner.BeginReceive(context.Background(), clusterID, ProtectionSealed)
	require.NoError(t, err)

	_, err = source.Export(context.Background(), recipient, clusterID, ProtectionSealed)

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
				_, err := source.Export(ctx, Recipient{}, uuid.New(), ProtectionSealed)
				return store, err
			},
		},
		{
			name: "install when the check for existing material fails",
			run: func(t *testing.T) (*failingStore, error) {
				source, _ := New(&memoryStore{bundle: &bundle})
				store := &failingStore{existsErr: errDisk}
				_, joiner := New(store)
				return store, relay(t, source, joiner, uuid.New(), ProtectionSealed)
			},
		},
		{
			name: "install when the existing material can't be read",
			run: func(t *testing.T) (*failingStore, error) {
				source, _ := New(&memoryStore{bundle: &bundle})
				store := &failingStore{memoryStore: memoryStore{bundle: &bundle}, readErr: errDisk}
				_, joiner := New(store)
				return store, relay(t, source, joiner, uuid.New(), ProtectionSealed)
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
	recipient, err := joiner.BeginReceive(context.Background(), clusterID, ProtectionSealed)
	require.NoError(t, err)

	sealed, err := source.Export(context.Background(), recipient, clusterID, ProtectionSealed)

	require.ErrorIs(t, err, ErrRejected)
	require.ErrorIs(t, err, material.ErrMalformed)
	assert.Empty(t, sealed.Payload)
}

// An unknown protection, as a newer controller might send, is rejected.
func TestInvalidRequests(t *testing.T) {
	const unknown = Protection(99)
	bundle := materialtest.NewBundle(t, "")
	ctx := context.Background()

	tests := map[string]func() error{
		"begin with an unknown protection": func() error {
			_, joiner := New(&memoryStore{})
			_, err := joiner.BeginReceive(ctx, uuid.New(), unknown)
			return err
		},
		"begin with the nil cluster ID": func() error {
			_, joiner := New(&memoryStore{})
			_, err := joiner.BeginReceive(ctx, uuid.Nil, ProtectionSealed)
			return err
		},
		"export with an unknown protection": func() error {
			source, _ := New(&memoryStore{bundle: &bundle})
			_, err := source.Export(ctx, Recipient{}, uuid.New(), unknown)
			return err
		},
		"install with an unknown protection": func() error {
			payload, err := bundle.Marshal()
			require.NoError(t, err)
			_, joiner := New(&memoryStore{})
			return joiner.Install(ctx, Sealed{Payload: payload}, uuid.New(), unknown)
		},
	}
	for name, call := range tests {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, call(), ErrInvalidRequest)
		})
	}
}
