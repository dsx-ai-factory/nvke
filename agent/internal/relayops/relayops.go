// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package relayops composes agent/internal/material and
// agent/internal/sealing into the agent's shared-material relay operations:
//
//   - Exporter.Export runs on a control-plane node that holds the material.
//   - Installer.BeginReceive and Installer.Install run on a joining
//     control-plane node.
//
// It exposes no sealing type.
// Errors name the file and the check that failed, never the contents.
package relayops

import (
	"context"
	"errors"
	"fmt"
	"io/fs"

	"github.com/google/uuid"

	"github.com/dsx-ai-factory/nvke/agent/internal/material"
	"github.com/dsx-ai-factory/nvke/agent/internal/sealing"
)

// Recipient is the public half of a joining node's one-time key.
type Recipient struct {
	PublicKey   []byte
	Attestation []byte
}

// Sealed is a copy of the shared material as the exporting node sealed it.
type Sealed struct {
	Payload []byte
}

// The kinds of error the entry points return. Each wraps the error from the
// layer that failed. Any other error is internal: the PKI directory failed.
var (
	// ErrInvalidRequest reports the nil UUID as a cluster ID, or a recipient
	// whose public key doesn't parse or that carries an attestation.
	ErrInvalidRequest = errors.New("invalid shared material request")
	// ErrNoPendingKey reports that no one-time key on the joining node opens
	// the sealed copy. A new attempt starts over with BeginReceive.
	ErrNoPendingKey = errors.New("no pending key")
	// ErrRejected reports material that a retry can't fix: a sealed copy for
	// a cluster other than the one BeginReceive named, a key that doesn't match its certificate or public key,
	// malformed material, different material already in the PKI directory, or
	// an exporting node whose PKI directory lacks the material.
	ErrRejected = errors.New("shared material rejected")
)

// New returns the Exporter and Installer for one node. They share one
// sealing.HPKE, so the one-time key that BeginReceive makes is the one
// Install opens with. Build them once per agent process.
func New(store material.PKIStore) (*Exporter, *Installer) {
	hpke := sealing.NewHPKE()
	return &Exporter{store: store, sealer: hpke},
		&Installer{store: store, receiver: hpke}
}

// Exporter serves Export on a node that holds the shared material.
type Exporter struct {
	store  material.PKIStore
	sealer sealing.Sealer
}

// Export reads the shared material from the PKI directory, checks that each
// private key matches its certificate or public key, and seals it to the
// Recipient for clusterID.
func (e *Exporter) Export(ctx context.Context, to Recipient, clusterID uuid.UUID) (Sealed, error) {
	bundle, err := e.store.Read()
	if errors.Is(err, fs.ErrNotExist) {
		// Retrying this node can't help: it doesn't hold the material.
		return Sealed{}, fmt.Errorf("%w: reading shared material: %w", ErrRejected, err)
	}
	if err != nil {
		return Sealed{}, classify(fmt.Errorf("reading shared material: %w", err))
	}
	if err := bundle.CheckKeys(); err != nil {
		return Sealed{}, classify(err)
	}
	plaintext, err := bundle.Marshal()
	if err != nil {
		return Sealed{}, classify(err)
	}
	sealed, err := e.sealer.Seal(ctx, plaintext, toSealingRecipient(to), clusterID)
	if err != nil {
		return Sealed{}, classify(err)
	}
	return Sealed(sealed), nil
}

// Installer serves BeginReceive and Install on a joining node.
type Installer struct {
	store    material.PKIStore
	receiver sealing.Receiver

	// Claim, when set, ties the PKI directory to the request's cluster. Install
	// calls it after the copy opens and passes its checks, and before it reads
	// or writes the PKI directory, so a failed install claims nothing. Install
	// returns its error as is.
	Claim func(clusterID uuid.UUID) error
}

// BeginReceive makes a one-time key for clusterID and returns its public half.
func (i *Installer) BeginReceive(ctx context.Context, clusterID uuid.UUID) (Recipient, error) {
	recipient, err := i.receiver.Begin(ctx, clusterID)
	if err != nil {
		return Recipient{}, classify(err)
	}
	return Recipient(recipient), nil
}

// Install opens s, checks that each private key matches its certificate or
// public key, and writes the material to the PKI directory. When the PKI
// directory already holds the shared material, Install writes nothing: it
// returns nil when that material equals the opened copy, which a retry after a
// lost response finds, and ErrRejected when it differs.
func (i *Installer) Install(ctx context.Context, s Sealed, clusterID uuid.UUID) error {
	plaintext, err := i.receiver.Open(ctx, sealing.Sealed(s), clusterID)
	if err != nil {
		return classify(err)
	}
	bundle, err := material.Unmarshal(plaintext, material.MaxBundleBytes)
	if err != nil {
		return classify(err)
	}
	if err := bundle.CheckKeys(); err != nil {
		return classify(err)
	}
	if i.Claim != nil {
		if err := i.Claim(clusterID); err != nil {
			return err
		}
	}

	exists, err := i.store.Exists()
	if err != nil {
		return classify(fmt.Errorf("checking for existing shared material: %w", err))
	}
	if exists {
		onDisk, err := i.store.Read()
		if err != nil {
			return classify(fmt.Errorf("reading existing shared material: %w", err))
		}
		if !onDisk.Equal(&bundle) {
			return classify(fmt.Errorf("%w: the PKI directory holds different shared material", material.ErrMismatch))
		}
		return nil
	}
	if err := i.store.Write(&bundle); err != nil {
		return classify(fmt.Errorf("writing shared material: %w", err))
	}
	return nil
}

// classify wraps err with the kind of error it is. err already names the
// file and check that failed and carries no material.
func classify(err error) error {
	var kind error
	switch {
	case errors.Is(err, sealing.ErrInvalidClusterID),
		errors.Is(err, sealing.ErrInvalidRecipient):
		kind = ErrInvalidRequest
	case errors.Is(err, sealing.ErrNoPendingKey):
		kind = ErrNoPendingKey
	case errors.Is(err, sealing.ErrClusterMismatch),
		errors.Is(err, material.ErrMalformed),
		errors.Is(err, material.ErrMismatch),
		errors.Is(err, material.ErrExists):
		kind = ErrRejected
	default:
		return err
	}
	return fmt.Errorf("%w: %w", kind, err)
}

func toSealingRecipient(r Recipient) sealing.Recipient {
	return sealing.Recipient(r)
}
