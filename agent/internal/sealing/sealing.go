// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package sealing protects a cluster's shared material while the NVKE
// controller relays it from a control-plane node that holds it to a joining
// one. It seals the material to the joiner's one-time key and opens it there.
// It treats the material as opaque bytes and never imports
// agent/internal/material, gRPC or the agent proto.
package sealing

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// Protection selects how the shared material is protected.
type Protection int

const (
	// ProtectionUnspecified is the zero value. The factory rejects it.
	ProtectionUnspecified Protection = iota
	// ProtectionSealed seals the material to each joining node's one-time key.
	ProtectionSealed
)

// Recipient is the public half of a joining node's one-time key.
type Recipient struct {
	PublicKey []byte
	// Attestation is reserved for a TPM attestation of PublicKey. Seal
	// rejects a non-empty one.
	Attestation []byte
}

// Sealed is a copy of the shared material as a Sealer produced it.
type Sealed struct {
	Payload []byte
}

// Sealer seals the shared material on the node that exports it.
type Sealer interface {
	Seal(ctx context.Context, plaintext []byte, to Recipient, clusterID uuid.UUID) (Sealed, error)
}

// Receiver holds a joining node's one-time key and opens what was sealed to it.
type Receiver interface {
	// Begin makes a one-time key for clusterID, replacing any pending key,
	// records clusterID, and returns the key's public half.
	Begin(ctx context.Context, clusterID uuid.UUID) (Recipient, error)
	// Open decrypts s with the pending key and destroys that key. It fails
	// unless clusterID is the one Begin recorded.
	Open(ctx context.Context, s Sealed, clusterID uuid.UUID) ([]byte, error)
}

// ProtectorFactory returns the Sealer and Receiver for a protection.
type ProtectorFactory interface {
	Sealer(p Protection) (Sealer, error)
	Receiver(p Protection) (Receiver, error)
}

// Errors name the check that failed and never carry key material.
var (
	// ErrUnspecifiedProtection is returned for ProtectionUnspecified and for
	// any value this agent doesn't know.
	ErrUnspecifiedProtection = errors.New("shared material protection is unspecified or unknown")
	// ErrInvalidRecipient is returned when a Recipient doesn't fit the
	// protection: its public key doesn't parse or it carries an attestation
	// this agent can't verify.
	ErrInvalidRecipient = errors.New("invalid shared material recipient")
	// ErrInvalidClusterID is returned for the nil UUID as a cluster ID.
	ErrInvalidClusterID = errors.New("shared material cluster ID is the nil UUID")
	// ErrNoPendingKey is returned when no pending one-time key opens the copy:
	// none was made, it expired, a newer Begin replaced it, an earlier Open
	// destroyed it, or the copy wasn't sealed to it. A new Begin starts over.
	ErrNoPendingKey = errors.New("no pending one-time key opens the shared material")
	// ErrClusterMismatch is returned when Open names a cluster ID other than
	// the one Begin recorded.
	ErrClusterMismatch = errors.New("cluster ID differs from the one Begin recorded")
)
