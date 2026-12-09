// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package materialrelay moves a cluster's shared material, the CA and
// service-account key pairs, from a joined control-plane node to a joining
// one. It orders the node-agent calls and carries the opaque Recipient and
// Sealed values between them; the node agent creates, seals, opens and checks
// the material. The package stores nothing. It reaches node agents only
// through its Agent port, which controller/internal/agent implements.
package materialrelay

// Protection selects how the node agents seal the shared material.
type Protection int

const (
	// ProtectionUnspecified is the zero value. Agents reject it.
	ProtectionUnspecified Protection = iota
	// ProtectionSealed seals the material to each joining node's one-time key.
	ProtectionSealed
)

// Recipient is the public half of a joining node's one-time key. The relay
// passes it from BeginReceive to Export without reading it.
type Recipient struct {
	PublicKey []byte
	// Attestation is reserved; the relay passes it through unread.
	Attestation []byte
}

// Sealed is a copy of the shared material as the source node's agent sealed
// it. The relay carries it and never reads Payload.
type Sealed struct {
	Payload []byte
}
