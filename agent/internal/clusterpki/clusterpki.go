// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package clusterpki holds the key, CSR and certificate checks for cluster CAs that an operator's Vault signs as
// intermediates of the NVKE root. It does no I/O: the caller stores keys and talks to Vault.
//
// Keys are ECDSA P-384 and signatures SHA-384 (CNSA 1.0). Callers hold keys as crypto.Signer, so a later move to
// another algorithm, such as ML-DSA, changes the key type here and nothing else.
package clusterpki

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

// GenerateCAKey returns a new ECDSA P-384 key for a cluster CA, and the key as a PKCS#8 PEM block.
func GenerateCAKey() (crypto.Signer, []byte, error) {
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generating P-384 key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, fmt.Errorf("encoding key: %w", err)
	}
	return key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

// CreateCSR returns a PEM certificate request for a CA with this common name, signed by key. Go picks the hash
// that matches the key: SHA-384 for P-384.
func CreateCSR(key crypto.Signer, commonName string) ([]byte, error) {
	if commonName == "" {
		return nil, errors.New("common name is empty")
	}
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: commonName}}, key)
	if err != nil {
		return nil, fmt.Errorf("creating CSR: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}), nil
}

// VerifyIntermediate parses the certificate Vault returned for a CSR and checks it before anything is written: the
// root matches the pinned SHA-384 fingerprint (hex), the certificate chains to that root, it is a CA that cannot
// sign further CAs, it holds key, and it carries commonName.
func VerifyIntermediate(certPEM, rootPEM []byte, rootSHA384 string, key crypto.PublicKey, commonName string) (*x509.Certificate, error) {
	root, err := parseOne(rootPEM)
	if err != nil {
		return nil, fmt.Errorf("root: %w", err)
	}
	sum := sha512.Sum384(root.Raw)
	if got := hex.EncodeToString(sum[:]); !strings.EqualFold(got, rootSHA384) {
		return nil, fmt.Errorf("root SHA-384 is %s, want %s", got, rootSHA384)
	}
	cert, err := parseOne(certPEM)
	if err != nil {
		return nil, fmt.Errorf("intermediate: %w", err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(root)
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return nil, fmt.Errorf("intermediate does not chain to the root: %w", err)
	}
	switch {
	case !cert.BasicConstraintsValid || !cert.IsCA:
		return nil, errors.New("intermediate is not a CA")
	case cert.MaxPathLen != 0 || !cert.MaxPathLenZero:
		return nil, errors.New("intermediate may sign further CAs: want a path length of 0")
	case cert.KeyUsage&x509.KeyUsageCertSign == 0:
		return nil, errors.New("intermediate lacks the certificate-signing key usage")
	case cert.Subject.CommonName != commonName:
		return nil, fmt.Errorf("intermediate common name is %q, want %q", cert.Subject.CommonName, commonName)
	}
	pub, ok := cert.PublicKey.(interface{ Equal(x crypto.PublicKey) bool })
	if !ok || !pub.Equal(key) {
		return nil, errors.New("intermediate does not hold this CA's key")
	}
	return cert, nil
}

// parseOne parses PEM that holds exactly one certificate and nothing else but surrounding whitespace.
func parseOne(data []byte) (*x509.Certificate, error) {
	trimmed := strings.TrimSpace(string(data))
	// pem.Decode skips text, and blocks it cannot parse, before the block it returns. So the input must start
	// with the certificate, and the decoded part must hold no other BEGIN line.
	if !strings.HasPrefix(trimmed, "-----BEGIN CERTIFICATE-----") {
		return nil, errors.New("no PEM certificate at the start")
	}
	block, rest := pem.Decode([]byte(trimmed))
	if block == nil || block.Type != "CERTIFICATE" {
		return nil, errors.New("no PEM certificate")
	}
	if strings.Count(trimmed[:len(trimmed)-len(rest)], "-----BEGIN") != 1 {
		return nil, errors.New("malformed PEM block before the certificate")
	}
	if len(strings.TrimSpace(string(rest))) != 0 {
		return nil, errors.New("content after the PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing certificate: %w", err)
	}
	return cert, nil
}
