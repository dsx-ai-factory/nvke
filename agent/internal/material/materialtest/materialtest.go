// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package materialtest builds shared-material bundles of real key pairs for tests.
package materialtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/agent/internal/material"
)

// sentinelHeader is the PEM header that carries a sentinel in each private
// key. PEM decoding keeps headers out of the key bytes, so the key still
// parses and matches its certificate.
const sentinelHeader = "Nvke-Test-Sentinel"

const pemCertificate = "CERTIFICATE"

// NewBundle returns shared material with real ECDSA P-256 key pairs. When
// sentinel isn't empty, each private key's PEM carries it in a header, so a
// test can search logs and errors for it.
func NewBundle(t *testing.T, sentinel string) material.Bundle {
	t.Helper()
	var b material.Bundle
	b.CACert, b.CAKey = newCA(t, "kubernetes", sentinel)
	b.FrontProxyCACert, b.FrontProxyCAKey = newCA(t, "front-proxy-ca", sentinel)
	b.EtcdCACert, b.EtcdCAKey = newCA(t, "etcd-ca", sentinel)

	key := newKey(t)
	b.SAKey = encodeKey(t, key, sentinel)
	pub, err := x509.MarshalPKIXPublicKey(key.Public())
	require.NoError(t, err)
	b.SAPublicKey = pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub})
	return b
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	return key
}

func encodeKey(t *testing.T, key *ecdsa.PrivateKey, sentinel string) []byte {
	t.Helper()
	der, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	block := &pem.Block{Type: "EC PRIVATE KEY", Bytes: der}
	if sentinel != "" {
		block.Headers = map[string]string{sentinelHeader: sentinel}
	}
	return pem.EncodeToMemory(block)
}

// newCA returns a self-signed CA certificate and its key, PEM-encoded.
func newCA(t *testing.T, name, sentinel string) ([]byte, []byte) {
	t.Helper()
	key := newKey(t)
	tmpl := caTemplate(name)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: der}), encodeKey(t, key, sentinel)
}

func caTemplate(name string) *x509.Certificate {
	return &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
}

// WithIntermediateCA replaces b's cluster CA with an intermediate that a new
// root signs, as an external PKI issues it: ca.crt holds the intermediate,
// then the root, and ca.key holds the intermediate's key.
func WithIntermediateCA(t *testing.T, b *material.Bundle) {
	t.Helper()
	rootKey := newKey(t)
	root := caTemplate("external-root")
	rootDER, err := x509.CreateCertificate(rand.Reader, root, root, rootKey.Public(), rootKey)
	require.NoError(t, err)
	root, err = x509.ParseCertificate(rootDER)
	require.NoError(t, err)

	key := newKey(t)
	der, err := x509.CreateCertificate(rand.Reader, caTemplate("kubernetes"), root, key.Public(), rootKey)
	require.NoError(t, err)
	b.CACert = append(
		pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: rootDER})...,
	)
	b.CAKey = encodeKey(t, key, "")
}

// Needles returns the strings whose presence in a log line or error would
// disclose the sentinel or a private key of b: the sentinel raw, in hex and
// base64-encoded at each byte alignment, and the start of each private key's
// DER in base64 and hex.
func Needles(t *testing.T, b *material.Bundle, sentinel string) []string {
	t.Helper()
	needles := []string{sentinel, hex.EncodeToString([]byte(sentinel))}
	encodings := []*base64.Encoding{base64.StdEncoding, base64.URLEncoding}
	for _, enc := range encodings {
		for shift := range 3 {
			// Base64 of data that holds the sentinel at an offset of shift
			// modulo 3 contains this middle part of the encoding.
			encoded := enc.EncodeToString(append(make([]byte, shift), sentinel...))
			needles = append(needles, encoded[4:len(encoded)-4])
		}
	}
	for _, key := range [][]byte{b.CAKey, b.FrontProxyCAKey, b.EtcdCAKey, b.SAKey} {
		block, _ := pem.Decode(key)
		require.NotNil(t, block)
		body := base64.StdEncoding.EncodeToString(block.Bytes)
		needles = append(needles, body[:48], hex.EncodeToString(block.Bytes)[:48])
	}
	return needles
}
