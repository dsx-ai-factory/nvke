// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package material

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newKey returns a key and its PEM encoding in the form kubeadm writes.
func newKey(t *testing.T, rsaKey bool) (crypto.Signer, []byte) {
	t.Helper()
	if rsaKey {
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		require.NoError(t, err)
		return key, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return key, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
}

// newCA returns a self-signed CA certificate and its key, PEM-encoded.
func newCA(t *testing.T, name string, rsaKey bool) ([]byte, []byte) {
	t.Helper()
	return newCert(t, name, rsaKey, true)
}

// newCert returns a self-signed certificate and its key, PEM-encoded.
func newCert(t *testing.T, name string, rsaKey, isCA bool) ([]byte, []byte) {
	t.Helper()
	key, keyPEM := newKey(t, rsaKey)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  isCA,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), keyPEM
}

// newSAPair returns a service-account private key and its public key, PEM-encoded.
func newSAPair(t *testing.T, rsaKey bool) ([]byte, []byte) {
	t.Helper()
	key, keyPEM := newKey(t, rsaKey)
	der, err := x509.MarshalPKIXPublicKey(key.Public())
	require.NoError(t, err)
	return keyPEM, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
}

func newBundle(t *testing.T, rsaKey bool) Bundle {
	t.Helper()
	var b Bundle
	b.CACert, b.CAKey = newCA(t, "kubernetes", rsaKey)
	b.FrontProxyCACert, b.FrontProxyCAKey = newCA(t, "front-proxy-ca", rsaKey)
	b.EtcdCACert, b.EtcdCAKey = newCA(t, "etcd-ca", rsaKey)
	b.SAKey, b.SAPublicKey = newSAPair(t, rsaKey)
	return b
}

func TestMarshalRoundTrip(t *testing.T) {
	b := newBundle(t, false)

	data, err := b.Marshal()
	require.NoError(t, err)
	got, err := Unmarshal(data, MaxBundleBytes)

	require.NoError(t, err)
	assert.Equal(t, b, got)
}

func TestMarshalRejectsEmptyFile(t *testing.T) {
	b := newBundle(t, false)
	b.EtcdCAKey = nil

	_, err := b.Marshal()

	require.ErrorIs(t, err, ErrMalformed)
	assert.Contains(t, err.Error(), EtcdCAKeyFile)
}

func TestMarshalRejectsOversizedBundle(t *testing.T) {
	b := newBundle(t, false)
	// A chain long enough to push the encoding over the limit.
	b.CACert = bytes.Repeat(b.CACert, MaxBundleBytes/len(b.CACert)+1)

	_, err := b.Marshal()

	require.ErrorIs(t, err, ErrMalformed)
	assert.Contains(t, err.Error(), "over the")
}

// wireWith marshals b, then lets edit change the wire files.
func wireWith(t *testing.T, b *Bundle, edit func(w *wireBundle)) []byte {
	t.Helper()
	data, err := b.Marshal()
	require.NoError(t, err)
	var w wireBundle
	require.NoError(t, json.Unmarshal(data, &w))
	edit(&w)
	out, err := json.Marshal(w)
	require.NoError(t, err)
	return out
}

func TestUnmarshalRejects(t *testing.T) {
	b := newBundle(t, false)
	valid, err := b.Marshal()
	require.NoError(t, err)

	tests := []struct {
		name     string
		data     []byte
		maxBytes int
		wantMsg  string
	}{
		{
			name:     "oversized input",
			data:     valid,
			maxBytes: len(valid) - 1,
			wantMsg:  "over the",
		},
		{
			name: "unexpected file name",
			data: wireWith(t, &b, func(w *wireBundle) {
				w.Files = append(w.Files, wireFile{Name: "apiserver.key", Data: []byte("x")})
			}),
			maxBytes: MaxBundleBytes,
			wantMsg:  `unexpected file "apiserver.key"`,
		},
		{
			name: "path outside the PKI directory",
			data: wireWith(t, &b, func(w *wireBundle) {
				w.Files[0].Name = "../ca.crt"
			}),
			maxBytes: MaxBundleBytes,
			wantMsg:  "unexpected file",
		},
		{
			name: "missing file",
			data: wireWith(t, &b, func(w *wireBundle) {
				w.Files = w.Files[:len(w.Files)-1]
			}),
			maxBytes: MaxBundleBytes,
			wantMsg:  "missing file " + SAPublicKeyFile,
		},
		{
			name: "duplicate file",
			data: wireWith(t, &b, func(w *wireBundle) {
				w.Files = append(w.Files, w.Files[0])
			}),
			maxBytes: MaxBundleBytes,
			wantMsg:  "duplicate file",
		},
		{
			name: "empty file",
			data: wireWith(t, &b, func(w *wireBundle) {
				w.Files[1].Data = nil
			}),
			maxBytes: MaxBundleBytes,
			wantMsg:  CAKeyFile + " is empty",
		},
		{
			name: "unknown version",
			data: wireWith(t, &b, func(w *wireBundle) {
				w.Version = 2
			}),
			maxBytes: MaxBundleBytes,
			wantMsg:  "format version 2",
		},
		{
			name:     "unknown field",
			data:     []byte(`{"version":1,"files":[],"extra":true}`),
			maxBytes: MaxBundleBytes,
			wantMsg:  "not valid JSON",
		},
		{
			name:     "trailing data",
			data:     append(append([]byte{}, valid...), []byte(" {}")...),
			maxBytes: MaxBundleBytes,
			wantMsg:  "trailing data",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Unmarshal(tt.data, tt.maxBytes)

			require.ErrorIs(t, err, ErrMalformed)
			assert.Contains(t, err.Error(), tt.wantMsg)
		})
	}
}

func TestCheckKeys(t *testing.T) {
	for _, rsaKey := range []bool{false, true} {
		b := newBundle(t, rsaKey)
		assert.NoError(t, b.CheckKeys(), "rsa=%v", rsaKey)
	}
}

func TestCheckKeysAcceptsPKCS8Keys(t *testing.T) {
	for _, rsaKey := range []bool{false, true} {
		b := newBundle(t, rsaKey)
		b.CAKey = pkcs8KeyPEM(t, b.CAKey)
		b.FrontProxyCAKey = pkcs8KeyPEM(t, b.FrontProxyCAKey)
		b.EtcdCAKey = pkcs8KeyPEM(t, b.EtcdCAKey)
		b.SAKey = pkcs8KeyPEM(t, b.SAKey)
		assert.NoError(t, b.CheckKeys(), "rsa=%v", rsaKey)
	}
}

func TestCheckKeysRejectsMismatchedKey(t *testing.T) {
	other := newBundle(t, false)
	tests := []struct {
		name    string
		edit    func(b *Bundle)
		wantMsg string
	}{
		{"cluster CA key", func(b *Bundle) { b.CAKey = other.CAKey }, CAKeyFile + " does not match " + CACertFile},
		{"front-proxy CA key", func(b *Bundle) { b.FrontProxyCAKey = b.CAKey }, FrontProxyCAKeyFile + " does not match"},
		{"etcd CA key", func(b *Bundle) { b.EtcdCAKey = other.EtcdCAKey }, EtcdCAKeyFile + " does not match"},
		{"service-account key", func(b *Bundle) { b.SAKey = other.SAKey }, SAKeyFile + " does not match " + SAPublicKeyFile},
		{"RSA key in PKCS #8 form for an ECDSA certificate", func(b *Bundle) {
			b.CAKey = pkcs8KeyPEM(t, newBundle(t, true).CAKey)
		}, CAKeyFile + " does not match " + CACertFile},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newBundle(t, false)
			tt.edit(&b)

			err := b.CheckKeys()

			require.ErrorIs(t, err, ErrMismatch)
			assert.Contains(t, err.Error(), tt.wantMsg)
			assert.NotContains(t, err.Error(), "PRIVATE KEY")
		})
	}
}

func TestCheckKeysRejectsMalformedInput(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(b *Bundle)
		wantMsg string
	}{
		{"key not PEM", func(b *Bundle) { b.CAKey = []byte("not pem") }, CAKeyFile + " is not PEM"},
		{"certificate not PEM", func(b *Bundle) { b.CACert = []byte("not pem") }, CACertFile + " is not PEM"},
		{"certificate with wrong PEM type", func(b *Bundle) { b.CACert = b.SAPublicKey }, CACertFile + ` has PEM type "PUBLIC KEY"`},
		{"chain with a key in it", func(b *Bundle) {
			b.EtcdCACert = append(append([]byte{}, b.EtcdCACert...), b.SAPublicKey...)
		}, EtcdCACertFile + ` has PEM type "PUBLIC KEY"`},
		{"chain followed by other data", func(b *Bundle) {
			b.EtcdCACert = append(append([]byte{}, b.EtcdCACert...), "trailing"...)
		}, EtcdCACertFile + " holds data after its certificates"},
		{"key with two PEM blocks", func(b *Bundle) {
			b.CAKey = append(append([]byte{}, b.CAKey...), b.CAKey...)
		}, CAKeyFile + " holds more than one PEM block"},
		{"sa.pub with two PEM blocks", func(b *Bundle) {
			b.SAPublicKey = append(append([]byte{}, b.SAPublicKey...), b.SAPublicKey...)
		}, SAPublicKeyFile + " holds more than one PEM block"},
		{"cluster CA certificate that isn't a CA", func(b *Bundle) {
			b.CACert, b.CAKey = newCert(t, "kubernetes", false, false)
		}, CACertFile + " is not a CA certificate"},
		{"front-proxy CA certificate that isn't a CA", func(b *Bundle) {
			b.FrontProxyCACert, b.FrontProxyCAKey = newCert(t, "front-proxy-ca", false, false)
		}, FrontProxyCACertFile + " is not a CA certificate"},
		{"etcd CA certificate that isn't a CA", func(b *Bundle) {
			b.EtcdCACert, b.EtcdCAKey = newCert(t, "etcd-ca", false, false)
		}, EtcdCACertFile + " is not a CA certificate"},
		{"certificate with PEM headers", func(b *Bundle) {
			block, _ := pem.Decode(b.CACert)
			block.Headers = map[string]string{"Comment": "first"}
			b.CACert = append(pem.EncodeToMemory(block), b.CACert...)
		}, CACertFile + " has a PEM block with headers"},
		{"certificate that doesn't parse", func(b *Bundle) {
			b.FrontProxyCACert = pemBlock("CERTIFICATE", []byte("not DER"))
		}, FrontProxyCACertFile + " is not a valid certificate"},
		{"sa.pub with wrong PEM type", func(b *Bundle) { b.SAPublicKey = b.CACert }, SAPublicKeyFile + ` has PEM type "CERTIFICATE"`},
		{"sa.pub that doesn't parse", func(b *Bundle) {
			b.SAPublicKey = pemBlock("PUBLIC KEY", []byte("not DER"))
		}, SAPublicKeyFile + " is not a valid public key"},
		{"sa.pub with a DSA key", func(b *Bundle) { b.SAPublicKey = dsaPublicKeyPEM(t) }, SAPublicKeyFile + " has an unsupported key type"},
		{"Ed25519 key in PKCS #8 form", func(b *Bundle) { b.EtcdCAKey = ed25519KeyPEM(t) }, EtcdCAKeyFile + " has an unsupported key type"},
		{"PKCS #8 key that doesn't parse", func(b *Bundle) {
			b.SAKey = pemBlock("PRIVATE KEY", []byte("not DER"))
		}, SAKeyFile + " is not a valid private key"},
		{"EC key that doesn't parse", func(b *Bundle) {
			b.SAKey = pemBlock("EC PRIVATE KEY", []byte("not DER"))
		}, SAKeyFile + " is not a valid private key"},
		{"RSA key that doesn't parse", func(b *Bundle) {
			b.CAKey = pemBlock("RSA PRIVATE KEY", []byte("not DER"))
		}, CAKeyFile + " is not a valid private key"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newBundle(t, false)
			tt.edit(&b)

			err := b.CheckKeys()

			require.ErrorIs(t, err, ErrMalformed)
			assert.Contains(t, err.Error(), tt.wantMsg)
		})
	}
}

func pemBlock(blockType string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: blockType, Bytes: der})
}

// pkcs8KeyPEM re-encodes an "RSA PRIVATE KEY" or "EC PRIVATE KEY" PEM key as
// a PKCS #8 "PRIVATE KEY" block, as an imported CA may hold it.
func pkcs8KeyPEM(t *testing.T, keyPEM []byte) []byte {
	t.Helper()
	block, _ := pem.Decode(keyPEM)
	require.NotNil(t, block)
	var key any
	var err error
	if block.Type == "RSA PRIVATE KEY" {
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	} else {
		key, err = x509.ParseECPrivateKey(block.Bytes)
	}
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pemBlock("PRIVATE KEY", der)
}

// ed25519KeyPEM returns a PKCS #8 Ed25519 key, a type kubeadm doesn't use.
func ed25519KeyPEM(t *testing.T) []byte {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pemBlock("PRIVATE KEY", der)
}

// dsaPublicKeyPEM returns a "PUBLIC KEY" block holding a DSA key, which
// x509.ParsePKIXPublicKey parses into a type with no Equal method.
func dsaPublicKeyPEM(t *testing.T) []byte {
	t.Helper()
	params, err := asn1.Marshal(struct{ P, Q, G *big.Int }{big.NewInt(23), big.NewInt(11), big.NewInt(4)})
	require.NoError(t, err)
	y, err := asn1.Marshal(big.NewInt(8))
	require.NoError(t, err)
	der, err := asn1.Marshal(struct {
		Algorithm pkix.AlgorithmIdentifier
		PublicKey asn1.BitString
	}{
		Algorithm: pkix.AlgorithmIdentifier{
			Algorithm:  asn1.ObjectIdentifier{1, 2, 840, 10040, 4, 1},
			Parameters: asn1.RawValue{FullBytes: params},
		},
		PublicKey: asn1.BitString{Bytes: y, BitLength: 8 * len(y)},
	})
	require.NoError(t, err)
	return pemBlock("PUBLIC KEY", der)
}

func TestBundleEqual(t *testing.T) {
	b := newBundle(t, false)
	same := b
	other := b
	other.SAPublicKey = newBundle(t, false).SAPublicKey

	assert.True(t, b.Equal(&same))
	assert.False(t, b.Equal(&other))
}
