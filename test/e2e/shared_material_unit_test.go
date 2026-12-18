// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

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
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestUnit_PrivateKeySentinels(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	ecDER, err := x509.MarshalECPrivateKey(ecKey)
	require.NoError(t, err)
	rsaPKCS8, err := x509.MarshalPKCS8PrivateKey(rsaKey)
	require.NoError(t, err)
	edPKCS8, err := x509.MarshalPKCS8PrivateKey(edKey)
	require.NoError(t, err)

	tests := []struct {
		name   string
		signer crypto.Signer
		block  *pem.Block
	}{
		{"RSA PKCS #1", rsaKey, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaKey)}},
		{"ECDSA SEC 1", ecKey, &pem.Block{Type: "EC PRIVATE KEY", Bytes: ecDER}},
		{"RSA PKCS #8", rsaKey, &pem.Block{Type: "PRIVATE KEY", Bytes: rsaPKCS8}},
		{"Ed25519 PKCS #8", edKey, &pem.Block{Type: "PRIVATE KEY", Bytes: edPKCS8}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keyPEM := pem.EncodeToMemory(tt.block)
			sentinels, err := privateKeySentinels(keyPEM)
			require.NoError(t, err)
			for _, sentinel := range sentinels {
				require.GreaterOrEqual(t, len(sentinel), minSentinelLength)
			}

			escaped, err := json.Marshal(string(keyPEM))
			require.NoError(t, err)
			for name, encoding := range map[string][]byte{
				"the PEM text":           keyPEM,
				"the escaped PEM text":   escaped,
				"the base64 of the DER":  []byte(base64.StdEncoding.EncodeToString(tt.block.Bytes)),
				"a JSON bytes field":     jsonBytesField(t, keyPEM),
				"a JSON bytes field + 1": jsonBytesField(t, append([]byte("x"), keyPEM...)),
				"a JSON bytes field + 2": jsonBytesField(t, append([]byte("xy"), keyPEM...)),
				"%x of the DER":          fmt.Appendf(nil, "%x", tt.block.Bytes),
				"%X of the DER":          fmt.Appendf(nil, "%X", tt.block.Bytes),
				"%x of the PEM text":     fmt.Appendf(nil, "%x", keyPEM),
				"%v of the DER":          fmt.Appendf(nil, "%v", tt.block.Bytes),
			} {
				require.True(t, containsAny(encoding, sentinels), "no sentinel matches %s", name)
			}

			public := publicEncodings(t, tt.signer)
			for name, encoding := range public {
				require.False(t, containsAny(encoding, sentinels), "a sentinel matches %s, which is public", name)
			}
		})
	}
}

func TestUnit_PrivateKeySentinelsRejectsWhatIsNotAKey(t *testing.T) {
	_, err := privateKeySentinels([]byte("not a key"))
	require.Error(t, err)

	_, err = privateKeySentinels(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: []byte{1, 2, 3}}))
	require.Error(t, err)
}

func TestUnit_LongestLineRun(t *testing.T) {
	encoded := string(bytes.Repeat([]byte("A"), 4*pemLineLength))
	tests := []struct {
		name        string
		first, last int
		wantLen     int
	}{
		{"inside one line, capped", 4, 60, sentinelLength},
		{"inside one line, short", 4, 24, 20},
		{"across a line break picks the longer side", 52, 84, 20},
		{"empty range", 8, 8, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Len(t, longestLineRun(encoded, tt.first, tt.last), tt.wantLen)
		})
	}
}

func TestUnit_LeakedKey(t *testing.T) {
	keys := []keySentinels{
		{path: "/a.key", sentinels: [][]byte{[]byte("sentinel-a")}},
		{path: "/b.key", sentinels: [][]byte{[]byte("sentinel-b")}},
	}
	require.Empty(t, leakedKey(keys, []byte("clean"), []byte("also clean")))
	require.Equal(t, "/b.key", leakedKey(keys, []byte("clean"), []byte("x sentinel-b y")))
	require.Empty(t, leakedKey(keys))
}

func TestUnit_ExportedSharedMaterialSince(t *testing.T) {
	since := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	record := func(at time.Time, method, errorText string) string {
		return fmt.Sprintf(`{"time":%q,"level":"INFO","msg":"grpc request received","method":%q,"error":%q}`,
			at.Format(time.RFC3339Nano), method, errorText)
	}
	before := since.Add(-time.Second)
	after := since.Add(time.Second)

	tests := []struct {
		name  string
		audit string
		want  bool
	}{
		{"a success after", record(after, exportSharedMaterialMethod, "nil"), true},
		{"a success at since", record(since, exportSharedMaterialMethod, "nil"), true},
		{"a success before", record(before, exportSharedMaterialMethod, "nil"), false},
		{"a failure after", record(after, exportSharedMaterialMethod, "rpc error: code = Unavailable"), false},
		{"another method after", record(after, "/proto.NodeAgent/InstallSharedMaterial", "nil"), false},
		{"a success among other lines", "not json\n" + record(before, exportSharedMaterialMethod, "nil") + "\n" +
			record(after, exportSharedMaterialMethod, "nil") + "\n", true},
		{"empty", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, exportedSharedMaterialSince([]byte(tt.audit), since))
		})
	}
}

// jsonBytesField is value as a JSON log writes a []byte field: base64.
func jsonBytesField(t *testing.T, value []byte) []byte {
	t.Helper()
	encoded, err := json.Marshal(struct {
		Material []byte `json:"material"`
	}{value})
	require.NoError(t, err)
	return encoded
}

// publicEncodings are the forms a log may carry signer's public key in: the
// public key and a self-signed certificate, as DER base64, PEM, and the
// base64 of the PEM.
func publicEncodings(t *testing.T, signer crypto.Signer) map[string][]byte {
	t.Helper()
	publicDER, err := x509.MarshalPKIXPublicKey(signer.Public())
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "kubernetes"},
		NotBefore:             time.Now(),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, template, template, signer.Public(), signer)
	require.NoError(t, err)

	encodings := make(map[string][]byte)
	for name, block := range map[string]*pem.Block{
		"the public key":  {Type: "PUBLIC KEY", Bytes: publicDER},
		"the certificate": {Type: "CERTIFICATE", Bytes: certDER},
	} {
		blockPEM := pem.EncodeToMemory(block)
		encodings[name+" DER base64"] = []byte(base64.StdEncoding.EncodeToString(block.Bytes))
		encodings[name+" PEM"] = blockPEM
		encodings[name+" PEM base64"] = []byte(base64.StdEncoding.EncodeToString(blockPEM))
		encodings[name+" DER"] = block.Bytes
		encodings[name+" DER %x"] = fmt.Appendf(nil, "%x", block.Bytes)
		encodings[name+" DER %v"] = fmt.Appendf(nil, "%v", block.Bytes)
	}
	return encodings
}
