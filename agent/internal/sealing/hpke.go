// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sealing

import (
	"context"
	"crypto/hpke"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

// PendingKeyTTL is how long a one-time key opens after its Begin.
const PendingKeyTTL = 15 * time.Minute

// payloadVersion1 is the first byte of an HPKE payload. It selects
// the HPKE suite MLKEM1024-P384, HKDF-SHA384 and AES-256-GCM, and is
// followed by the encapsulated key and the ciphertext. MLKEM1024-P384 is the
// ML-KEM-1024 and P-384 hybrid KEM of draft-ietf-hpke-pq.
const payloadVersion1 byte = 1

// infoLabel starts the HPKE info, so a ciphertext made for another purpose
// under the same key doesn't open here. With the zero byte and the cluster ID,
// the info is 30 bytes, within the 64 that RFC 9180 section 7.2.1 recommends
// implementations accept.
const infoLabel = "nvke relay v1"

// HPKE seals and opens the shared material with HPKE (RFC 9180), in the suite
// payloadVersion1 names, with the cluster ID in the HPKE info. Build one per
// agent process and use it for both Begin and Open, so they share the
// pending key.
//
// It holds at most one pending one-time key, in memory, so an agent restart
// destroys it. A newer Begin replaces it, and Open destroys it. After
// PendingKeyTTL the key no longer opens, and the next Begin or Open drops it.
type HPKE struct {
	now func() time.Time

	mu      sync.Mutex
	pending *pendingKey
}

type pendingKey struct {
	key hpke.PrivateKey
	// clusterID is the cluster ID that Begin recorded. Open accepts only
	// this one.
	clusterID uuid.UUID
	expires   time.Time
}

var (
	_ Sealer   = (*HPKE)(nil)
	_ Receiver = (*HPKE)(nil)
)

// NewHPKE returns an HPKE with no pending one-time key.
func NewHPKE() *HPKE {
	return &HPKE{now: time.Now}
}

// suite returns the HPKE suite of payloadVersion1.
func suite() (hpke.KEM, hpke.KDF, hpke.AEAD) {
	return hpke.MLKEM1024P384(), hpke.HKDFSHA384(), hpke.AES256GCM()
}

// Seal encrypts plaintext to the Recipient's public key, bound to clusterID.
// It rejects a Recipient that carries an attestation, because this agent
// verifies none.
func (p *HPKE) Seal(_ context.Context, plaintext []byte, to Recipient, clusterID uuid.UUID) (Sealed, error) {
	if err := checkClusterID(clusterID); err != nil {
		return Sealed{}, err
	}
	if len(to.Attestation) != 0 {
		return Sealed{}, fmt.Errorf("%w: attestation is not supported", ErrInvalidRecipient)
	}
	kem, kdf, aead := suite()
	pub, err := kem.NewPublicKey(to.PublicKey)
	if err != nil {
		return Sealed{}, fmt.Errorf("%w: public key is not an MLKEM1024-P384 key", ErrInvalidRecipient)
	}
	ciphertext, err := hpke.Seal(pub, kdf, aead, info(clusterID), plaintext)
	if err != nil {
		return Sealed{}, fmt.Errorf("seal shared material: %w", err)
	}
	payload := make([]byte, 0, 1+len(ciphertext))
	payload = append(payload, payloadVersion1)
	payload = append(payload, ciphertext...)
	return Sealed{Payload: payload}, nil
}

// Begin makes a one-time key for clusterID, replacing any pending key, and
// returns its public half. It records clusterID, so the key opens only a copy
// sealed for that cluster. It makes the key under the lock, so the pending key
// is always the one whose public half the last Begin returned.
func (p *HPKE) Begin(_ context.Context, clusterID uuid.UUID) (Recipient, error) {
	if err := checkClusterID(clusterID); err != nil {
		return Recipient{}, err
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	kem, _, _ := suite()
	key, err := kem.GenerateKey()
	if err != nil {
		return Recipient{}, fmt.Errorf("generate one-time key: %w", err)
	}
	p.pending = &pendingKey{key: key, clusterID: clusterID, expires: p.now().Add(PendingKeyTTL)}
	return Recipient{PublicKey: key.PublicKey().Bytes()}, nil
}

// Open decrypts s with the pending key and destroys that key, whether or not
// s decrypts, so a caller gets one attempt per key and can't probe it with
// altered payloads. It returns ErrClusterMismatch when clusterID isn't the one
// Begin recorded, and ErrNoPendingKey when no key is pending or s doesn't
// decrypt under it, such as a late copy sealed to a key that a newer Begin
// replaced.
func (p *HPKE) Open(_ context.Context, s Sealed, clusterID uuid.UUID) ([]byte, error) {
	if err := checkClusterID(clusterID); err != nil {
		return nil, err
	}
	key, recorded, err := p.take()
	if err != nil {
		return nil, err
	}
	if recorded != clusterID {
		return nil, ErrClusterMismatch
	}
	if len(s.Payload) == 0 || s.Payload[0] != payloadVersion1 {
		return nil, fmt.Errorf("%w: the copy has an unknown format", ErrNoPendingKey)
	}
	_, kdf, aead := suite()
	plaintext, err := hpke.Open(key, kdf, aead, info(clusterID), s.Payload[1:])
	if err != nil {
		return nil, fmt.Errorf("%w: the copy doesn't decrypt under the pending key", ErrNoPendingKey)
	}
	return plaintext, nil
}

// take removes and returns the pending key and the cluster ID Begin recorded
// with it.
func (p *HPKE) take() (hpke.PrivateKey, uuid.UUID, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	pending := p.pending
	p.pending = nil
	if pending == nil || !p.now().Before(pending.expires) {
		return nil, uuid.Nil, ErrNoPendingKey
	}
	return pending.key, pending.clusterID, nil
}

// checkClusterID returns ErrInvalidClusterID for the nil UUID.
func checkClusterID(clusterID uuid.UUID) error {
	if clusterID == uuid.Nil {
		return ErrInvalidClusterID
	}
	return nil
}

// info encodes the HPKE info: the label, a zero byte, then the cluster ID's 16
// bytes.
func info(clusterID uuid.UUID) []byte {
	b := make([]byte, 0, len(infoLabel)+1+len(clusterID))
	b = append(b, infoLabel...)
	b = append(b, 0)
	return append(b, clusterID[:]...)
}
