// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sealing

// Factory is the ProtectorFactory. It holds one protector per protection, so
// the Receiver that runs Begin is the one that later runs Open.
type Factory struct {
	sealed *hpkeProtector
}

var _ ProtectorFactory = (*Factory)(nil)

// protector seals and opens for one protection.
type protector interface {
	Sealer
	Receiver
}

// NewFactory returns a Factory with no pending one-time key.
func NewFactory() *Factory {
	return &Factory{sealed: newHPKEProtector()}
}

// Sealer returns the Sealer for p, or ErrUnspecifiedProtection.
func (f *Factory) Sealer(p Protection) (Sealer, error) {
	return f.protector(p)
}

// Receiver returns the Receiver for p, or ErrUnspecifiedProtection.
func (f *Factory) Receiver(p Protection) (Receiver, error) {
	return f.protector(p)
}

func (f *Factory) protector(p Protection) (protector, error) {
	switch p {
	case ProtectionSealed:
		return f.sealed, nil
	case ProtectionUnspecified:
		return nil, ErrUnspecifiedProtection
	}
	return nil, ErrUnspecifiedProtection
}
