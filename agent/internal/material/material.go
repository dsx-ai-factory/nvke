// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package material holds and checks a cluster's shared material: the
// cluster CA, front-proxy CA, etcd CA and service-account key pairs that
// every control-plane node holds. kubeadm init writes it on the first
// control-plane node, and the relay copies it to each joining one. This
// package owns the Bundle format, checks keys against certificates, and
// defines PKIStore. It never generates keys, and never imports sealing or gRPC.
package material

import (
	"bytes"
	"errors"
	"fmt"
)

// The eight files of the shared material, relative to the PKI directory.
// They are kubeadm's names. A CA certificate file holds the CA certificate,
// optionally followed by the rest of its chain. Every other file holds exactly
// one PEM block.
const (
	CACertFile           = "ca.crt"
	CAKeyFile            = "ca.key"
	FrontProxyCACertFile = "front-proxy-ca.crt"
	FrontProxyCAKeyFile  = "front-proxy-ca.key"
	EtcdCACertFile       = "etcd/ca.crt"
	EtcdCAKeyFile        = "etcd/ca.key"
	SAKeyFile            = "sa.key"
	SAPublicKeyFile      = "sa.pub"
)

// MaxBundleBytes bounds a marshaled Bundle. The eight PEM files of a 4096-bit
// RSA bundle marshal to under 32 KiB, which leaves room for a short chain in
// each CA certificate file.
const MaxBundleBytes = 64 << 10

var (
	// ErrMalformed reports a Bundle or a marshaled Bundle that cannot be
	// parsed.
	ErrMalformed = errors.New("malformed shared material")
	// ErrMismatch reports a private key that doesn't match its certificate or
	// public key, or material that differs from the material already installed.
	ErrMismatch = errors.New("shared material mismatch")
)

// Bundle is the shared material, one PEM-encoded file per field. It holds
// private keys: never log it or put its contents in an error.
type Bundle struct {
	CACert           []byte
	CAKey            []byte
	FrontProxyCACert []byte
	FrontProxyCAKey  []byte
	EtcdCACert       []byte
	EtcdCAKey        []byte
	SAKey            []byte
	SAPublicKey      []byte
}

// File is one file of a Bundle.
type File struct {
	// Name is the path relative to the PKI directory.
	Name string
	// Content is the PEM-encoded content.
	Content []byte
}

// Files returns the bundle's eight files in a fixed order.
func (b *Bundle) Files() []File {
	return []File{
		{Name: CACertFile, Content: b.CACert},
		{Name: CAKeyFile, Content: b.CAKey},
		{Name: FrontProxyCACertFile, Content: b.FrontProxyCACert},
		{Name: FrontProxyCAKeyFile, Content: b.FrontProxyCAKey},
		{Name: EtcdCACertFile, Content: b.EtcdCACert},
		{Name: EtcdCAKeyFile, Content: b.EtcdCAKey},
		{Name: SAKeyFile, Content: b.SAKey},
		{Name: SAPublicKeyFile, Content: b.SAPublicKey},
	}
}

// FileNames returns the names of the eight files in the order Files uses.
func FileNames() []string {
	var b Bundle
	files := b.Files()
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.Name
	}
	return names
}

// field returns a pointer to the field that holds the named file, or nil for
// a name outside the bundle.
func (b *Bundle) field(name string) *[]byte {
	switch name {
	case CACertFile:
		return &b.CACert
	case CAKeyFile:
		return &b.CAKey
	case FrontProxyCACertFile:
		return &b.FrontProxyCACert
	case FrontProxyCAKeyFile:
		return &b.FrontProxyCAKey
	case EtcdCACertFile:
		return &b.EtcdCACert
	case EtcdCAKeyFile:
		return &b.EtcdCAKey
	case SAKeyFile:
		return &b.SAKey
	case SAPublicKeyFile:
		return &b.SAPublicKey
	default:
		return nil
	}
}

// Set stores content as the named file. It fails for a name outside the
// bundle.
func (b *Bundle) Set(name string, content []byte) error {
	dst := b.field(name)
	if dst == nil {
		return fmt.Errorf("%w: unexpected file %q", ErrMalformed, name)
	}
	*dst = content
	return nil
}

// Equal reports whether b and other hold the same bytes in each file.
func (b *Bundle) Equal(other *Bundle) bool {
	mine, theirs := b.Files(), other.Files()
	for i := range mine {
		if !bytes.Equal(mine[i].Content, theirs[i].Content) {
			return false
		}
	}
	return true
}
