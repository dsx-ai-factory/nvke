// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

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
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testCN = "kubernetes-ca 4f6c1c1e-0000-4000-8000-000000000001"

// testRoot is a self-signed P-384 root, like the one setup-vault-pki.sh creates.
type testRoot struct {
	cert *x509.Certificate
	key  crypto.Signer
	pem  []byte
	pin  string
}

func newTestRoot(t *testing.T) testRoot {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "NVKE cluster root CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLen:            1,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	sum := sha512.Sum384(der)
	return testRoot{cert: cert, key: key, pem: pemCert(der), pin: hex.EncodeToString(sum[:])}
}

// sign issues a certificate for pub under r, as Vault's sign-intermediate would, after mutate edits the template.
func (r testRoot) sign(t *testing.T, pub crypto.PublicKey, mutate func(*x509.Certificate)) []byte {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: testCN},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
	}
	if mutate != nil {
		mutate(tmpl)
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, r.cert, pub, r.key)
	require.NoError(t, err)
	return pemCert(der)
}

func pemCert(der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func TestGenerateCAKey(t *testing.T) {
	key, keyPEM, err := GenerateCAKey()
	require.NoError(t, err)

	ec, ok := key.Public().(*ecdsa.PublicKey)
	require.True(t, ok, "key is %T, want ECDSA", key.Public())
	assert.Equal(t, elliptic.P384(), ec.Curve)

	block, rest := pem.Decode(keyPEM)
	require.NotNil(t, block)
	assert.Empty(t, rest)
	assert.Equal(t, "PRIVATE KEY", block.Type)
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	require.NoError(t, err)
	assert.True(t, key.(*ecdsa.PrivateKey).Equal(parsed), "the PEM holds a different key")
}

func TestCreateCSR(t *testing.T) {
	key, _, err := GenerateCAKey()
	require.NoError(t, err)

	csrPEM, err := CreateCSR(key, testCN)
	require.NoError(t, err)

	block, _ := pem.Decode(csrPEM)
	require.NotNil(t, block)
	assert.Equal(t, "CERTIFICATE REQUEST", block.Type)
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	require.NoError(t, err)
	require.NoError(t, csr.CheckSignature())
	assert.Equal(t, testCN, csr.Subject.CommonName)
	assert.Equal(t, x509.ECDSAWithSHA384, csr.SignatureAlgorithm)
	assert.True(t, key.Public().(*ecdsa.PublicKey).Equal(csr.PublicKey))
}

func TestCreateCSRRefusesEmptyCommonName(t *testing.T) {
	key, _, err := GenerateCAKey()
	require.NoError(t, err)

	_, err = CreateCSR(key, "")
	assert.ErrorContains(t, err, "common name is empty")
}

func TestVerifyIntermediate(t *testing.T) {
	root := newTestRoot(t)
	other := newTestRoot(t)
	key, _, err := GenerateCAKey()
	require.NoError(t, err)
	strangerKey, _, err := GenerateCAKey()
	require.NoError(t, err)
	valid := root.sign(t, key.Public(), nil)

	tests := []struct {
		name    string
		cert    []byte
		rootPEM []byte
		pin     string
		cn      string
		wantErr string
	}{
		{name: "valid intermediate", cert: valid},
		{name: "pin in upper case", cert: valid, pin: strings.ToUpper(root.pin)},
		{name: "root does not match the pin", cert: valid, pin: other.pin, wantErr: "root SHA-384 is"},
		{name: "signed by another root", cert: other.sign(t, key.Public(), nil), wantErr: "does not chain to the root"},
		{name: "another root presented with its own pin", cert: valid, rootPEM: other.pem, pin: other.pin, wantErr: "does not chain to the root"},
		{name: "holds another key", cert: root.sign(t, strangerKey.Public(), nil), wantErr: "does not hold this CA's key"},
		{
			name: "not a CA",
			cert: root.sign(t, key.Public(), func(c *x509.Certificate) {
				c.IsCA, c.MaxPathLenZero, c.KeyUsage = false, false, x509.KeyUsageDigitalSignature
			}),
			wantErr: "not a CA",
		},
		{
			name:    "may sign further CAs",
			cert:    root.sign(t, key.Public(), func(c *x509.Certificate) { c.MaxPathLen, c.MaxPathLenZero = -1, false }),
			wantErr: "path length of 0",
		},
		{
			name:    "lacks cert-sign usage",
			cert:    root.sign(t, key.Public(), func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageDigitalSignature }),
			wantErr: "certificate-signing key usage",
		},
		{name: "wrong common name", cert: valid, cn: "kubernetes-ca another-cluster", wantErr: "common name is"},
		{
			name: "expired",
			cert: root.sign(t, key.Public(), func(c *x509.Certificate) {
				c.NotBefore, c.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
			}),
			wantErr: "does not chain to the root",
		},
		{name: "surrounding whitespace", cert: append(append([]byte("\n  \n"), valid...), "\n\n"...)},
		{name: "not PEM", cert: []byte("not a certificate"), wantErr: "no PEM certificate"},
		{name: "spaces on the BEGIN line", cert: append([]byte(" \t"), valid...)},
		{name: "text before the certificate", cert: append([]byte("injected\n"), valid...), wantErr: "no PEM certificate at the start"},
		{
			name:    "malformed certificate block before the certificate",
			cert:    append([]byte("-----BEGIN CERTIFICATE-----\n!!not base64!!\n-----END CERTIFICATE-----\n"), valid...),
			wantErr: "malformed PEM block before the certificate",
		},
		{name: "two certificates", cert: append(append([]byte{}, valid...), root.pem...), wantErr: "content after the PEM certificate"},
		{name: "text after the certificate", cert: append(append([]byte{}, valid...), "trailing"...), wantErr: "content after the PEM certificate"},
		{name: "a private key, not a certificate", cert: []byte("-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\n"), wantErr: "no PEM certificate"},
		{name: "root not PEM", cert: valid, rootPEM: []byte("garbage"), wantErr: "root: no PEM certificate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rootPEM, pin, cn := root.pem, root.pin, testCN
			if tt.rootPEM != nil {
				rootPEM = tt.rootPEM
			}
			if tt.pin != "" {
				pin = tt.pin
			}
			if tt.cn != "" {
				cn = tt.cn
			}

			cert, err := VerifyIntermediate(tt.cert, rootPEM, pin, key.Public(), cn)

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Nil(t, cert)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, testCN, cert.Subject.CommonName)
		})
	}
}
