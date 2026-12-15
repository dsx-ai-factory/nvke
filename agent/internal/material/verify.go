// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package material

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"fmt"
)

// The PEM block types kubeadm reads.
const (
	pemCertificate   = "CERTIFICATE"
	pemPublicKey     = "PUBLIC KEY"
	pemRSAPrivateKey = "RSA PRIVATE KEY"
	pemECPrivateKey  = "EC PRIVATE KEY"
	pemPrivateKey    = "PRIVATE KEY"
)

// publicKey is the Equal method every crypto public key type implements.
type publicKey interface {
	Equal(x crypto.PublicKey) bool
}

// CheckKeys checks that each CA private key matches the first certificate in
// its certificate file, that the certificate is a CA, and that sa.key matches
// sa.pub. A CA certificate file may hold a chain: each block must be a
// certificate. Errors name the file and the check, never the contents.
func (b *Bundle) CheckKeys() error {
	pairs := []struct {
		pubName, keyName string
		pub, key         []byte
		isCert           bool
	}{
		{CACertFile, CAKeyFile, b.CACert, b.CAKey, true},
		{FrontProxyCACertFile, FrontProxyCAKeyFile, b.FrontProxyCACert, b.FrontProxyCAKey, true},
		{EtcdCACertFile, EtcdCAKeyFile, b.EtcdCACert, b.EtcdCAKey, true},
		{SAPublicKeyFile, SAKeyFile, b.SAPublicKey, b.SAKey, false},
	}
	for _, p := range pairs {
		var pub publicKey
		var err error
		if p.isCert {
			pub, err = caPublicKey(p.pubName, p.pub)
		} else {
			pub, err = parsePublicKey(p.pubName, p.pub)
		}
		if err != nil {
			return err
		}
		signer, err := parsePrivateKey(p.keyName, p.key)
		if err != nil {
			return err
		}
		if !pub.Equal(signer.Public()) {
			return fmt.Errorf("%w: %s does not match %s", ErrMismatch, p.keyName, p.pubName)
		}
	}
	return nil
}

// decodeOnePEM decodes data as one PEM block. pem.Decode skips text before
// the block; text after it is rejected.
func decodeOnePEM(name string, data []byte) (*pem.Block, error) {
	block, rest := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%w: %s is not PEM", ErrMalformed, name)
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, fmt.Errorf("%w: %s holds more than one PEM block", ErrMalformed, name)
	}
	return block, nil
}

// caPublicKey returns the public key of the first certificate in a CA
// certificate file. kubeadm refuses a CA certificate that isn't marked as a CA.
func caPublicKey(name string, data []byte) (publicKey, error) {
	cert, err := parseCertificateChain(name, data)
	if err != nil {
		return nil, err
	}
	if !cert.IsCA {
		return nil, fmt.Errorf("%w: %s is not a CA certificate", ErrMalformed, name)
	}
	return asPublicKey(name, cert.PublicKey)
}

// parseCertificateChain parses data as one or more CERTIFICATE blocks and
// returns the first. pem.Decode skips text before each block; text after the
// last is rejected. client-go, which kubeadm reads certificates with, skips a
// block with PEM headers and would pick a different first certificate, so a
// block with headers is rejected.
func parseCertificateChain(name string, data []byte) (*x509.Certificate, error) {
	var first *x509.Certificate
	rest := data
	for {
		block, next := pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != pemCertificate {
			return nil, fmt.Errorf("%w: %s has PEM type %q, want %q", ErrMalformed, name, block.Type, pemCertificate)
		}
		if len(block.Headers) != 0 {
			return nil, fmt.Errorf("%w: %s has a PEM block with headers", ErrMalformed, name)
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%w: %s is not a valid certificate", ErrMalformed, name)
		}
		if first == nil {
			first = cert
		}
		rest = next
	}
	if first == nil {
		return nil, fmt.Errorf("%w: %s is not PEM", ErrMalformed, name)
	}
	if len(bytes.TrimSpace(rest)) != 0 {
		return nil, fmt.Errorf("%w: %s holds data after its certificates", ErrMalformed, name)
	}
	return first, nil
}

func parsePublicKey(name string, data []byte) (publicKey, error) {
	block, err := decodeOnePEM(name, data)
	if err != nil {
		return nil, err
	}
	if block.Type != pemPublicKey {
		return nil, fmt.Errorf("%w: %s has PEM type %q, want %q", ErrMalformed, name, block.Type, pemPublicKey)
	}
	key, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: %s is not a valid public key", ErrMalformed, name)
	}
	return asPublicKey(name, key)
}

func asPublicKey(name string, key any) (publicKey, error) {
	pub, ok := key.(publicKey)
	if !ok {
		return nil, fmt.Errorf("%w: %s has an unsupported key type %T", ErrMalformed, name, key)
	}
	return pub, nil
}

// parsePrivateKey parses a PEM private key: RSA or ECDSA, in PKCS #1, SEC 1
// or PKCS #8 form, as kubeadm reads them. Its errors never wrap the parser's,
// so no key bytes reach an error.
func parsePrivateKey(name string, data []byte) (crypto.Signer, error) {
	block, err := decodeOnePEM(name, data)
	if err != nil {
		return nil, err
	}
	var key any
	switch block.Type {
	case pemRSAPrivateKey:
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case pemECPrivateKey:
		key, err = x509.ParseECPrivateKey(block.Bytes)
	case pemPrivateKey:
		key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	default:
		return nil, fmt.Errorf("%w: %s has an unsupported PEM type %q", ErrMalformed, name, block.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %s is not a valid private key", ErrMalformed, name)
	}
	switch signer := key.(type) {
	case *rsa.PrivateKey:
		return signer, nil
	case *ecdsa.PrivateKey:
		return signer, nil
	default:
		return nil, fmt.Errorf("%w: %s has an unsupported key type %T", ErrMalformed, name, key)
	}
}
