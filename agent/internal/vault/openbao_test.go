//go:build openbao_integration

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vault

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These tests run the client against a pinned OpenBao dev server over TLS: make -C agent test-vault.

const (
	testNamespace = "nvke"
	testIssuer    = "https://issuer.example.test"
	testAudience  = "nvke:pki:agent"
	testSubject   = "spiffe://example.test/tenant/t/service/cp-node-agent/cluster/abc/bm/node-1"
	testRole      = "nvke-cluster-abc"
	testCN        = "kubernetes-ca abc"
)

// bao is a running OpenBao dev server configured like an NVKE namespace with one cluster's agent role.
type bao struct {
	addr   string
	caPEM  []byte
	jwtKey *ecdsa.PrivateKey
	root   *x509.Certificate
	admin  *http.Client
}

func startBao(t *testing.T) *bao {
	t.Helper()
	bin := os.Getenv("NVKE_TEST_OPENBAO_BIN")
	if bin == "" {
		t.Fatal("NVKE_TEST_OPENBAO_BIN is unset: run make -C agent test-vault")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	certDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, "server", "-dev", "-dev-tls", "-dev-tls-cert-dir="+certDir, //nolint:gosec // the pinned test binary
		"-dev-root-token-id=root", "-dev-listen-address="+addr)
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("openbao output:\n%s", logs.String())
		}
	})

	var caPEM []byte
	require.Eventually(t, func() bool {
		caPEM, err = os.ReadFile(filepath.Join(certDir, "vault-ca.pem"))
		return err == nil && len(caPEM) > 0
	}, 30*time.Second, 100*time.Millisecond, "openbao did not write its dev CA")
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(caPEM))
	b := &bao{addr: addr, caPEM: caPEM, admin: &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}}
	require.Eventually(t, func() bool {
		resp, err := b.admin.Get("https://" + addr + "/v1/sys/health")
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}, 30*time.Second, 100*time.Millisecond, "openbao did not become healthy")

	b.jwtKey, err = ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	pubDER, err := x509.MarshalPKIXPublicKey(b.jwtKey.Public())
	require.NoError(t, err)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))

	b.adminWrite(t, "", "sys/namespaces/"+testNamespace, nil)
	b.adminWrite(t, testNamespace, "sys/mounts/nvke-pki", map[string]any{"type": "pki", "config": map[string]any{"max_lease_ttl": "87600h"}})
	rootResp := b.adminWrite(t, testNamespace, "nvke-pki/root/generate/internal", map[string]any{
		"common_name": "NVKE cluster root CA", "issuer_name": "nvke-root", "key_type": "ec", "key_bits": 384, "ttl": "87600h", "max_path_length": 1,
	})
	b.root = parseCertPEM(t, rootResp["data"].(map[string]any)["certificate"].(string))
	b.adminWrite(t, testNamespace, "sys/auth/nvke-jwt", map[string]any{"type": "jwt"})
	b.adminWrite(t, testNamespace, "auth/nvke-jwt/config", map[string]any{
		"jwt_validation_pubkeys": []string{pubPEM}, "bound_issuer": testIssuer, "jwt_supported_algs": []string{"ES384"},
	})
	b.adminWrite(t, testNamespace, "sys/policies/acl/"+testRole, map[string]any{
		"policy": `path "nvke-pki/issuer/nvke-root/sign-intermediate" { capabilities = ["update"] }`,
	})
	b.adminWrite(t, testNamespace, "auth/nvke-jwt/role/"+testRole, map[string]any{
		"role_type": "jwt", "user_claim": "sub", "bound_subject": testSubject, "bound_audiences": []string{testAudience},
		"token_policies": []string{testRole}, "token_no_default_policy": true, "token_ttl": "5m",
	})
	return b
}

// adminWrite POSTs body with the root token and returns the decoded response, which must be a success.
func (b *bao) adminWrite(t *testing.T, namespace, path string, body any) map[string]any {
	t.Helper()
	encoded, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, "https://"+b.addr+"/v1/"+path, bytes.NewReader(encoded))
	require.NoError(t, err)
	req.Header.Set("X-Vault-Token", "root")
	if namespace != "" {
		req.Header.Set("X-Vault-Namespace", namespace)
	}
	resp, err := b.admin.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	require.Less(t, resp.StatusCode, 300, "%s: %v", path, out)
	return out
}

func (b *bao) client(t *testing.T, namespace string) *Client {
	t.Helper()
	c, err := New(Config{Address: "https://" + b.addr, Namespace: namespace, CAPEM: b.caPEM, Timeout: 10 * time.Second})
	require.NoError(t, err)
	return c
}

// jwt returns a JWT signed with the key the auth mount trusts.
func (b *bao) jwt(t *testing.T, audience string) string {
	t.Helper()
	now := time.Now()
	signed, err := jwt.NewWithClaims(jwt.SigningMethodES384, jwt.MapClaims{
		"iss": testIssuer, "sub": testSubject, "aud": audience, "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
	}).SignedString(b.jwtKey)
	require.NoError(t, err)
	return signed
}

func parseCertPEM(t *testing.T, s string) *x509.Certificate {
	t.Helper()
	block, _ := pem.Decode([]byte(s))
	require.NotNil(t, block, "no PEM in %q", s)
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return cert
}

func TestOpenBaoLoginAndSignIntermediate(t *testing.T) {
	b := startBao(t)
	c := b.client(t, testNamespace)
	ctx := context.Background()

	token, err := c.Login(ctx, "nvke-jwt", testRole, b.jwt(t, testAudience))
	require.NoError(t, err)

	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: testCN}}, key)
	require.NoError(t, err)
	raw, err := c.SignIntermediate(ctx, token, SignRequest{
		PKIMount: "nvke-pki", IssuerRef: "nvke-root", CSRPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})),
		CommonName: testCN, TTL: 24 * time.Hour,
	})
	require.NoError(t, err)

	signed, err := ParseSignResponse(raw)
	require.NoError(t, err)
	cert := parseCertPEM(t, signed.CertificatePEM)
	assert.Equal(t, b.root.Raw, parseCertPEM(t, signed.IssuingCAPEM).Raw, "the issuer is the NVKE root")
	roots := x509.NewCertPool()
	roots.AddCert(b.root)
	_, err = cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
	require.NoError(t, err)
	assert.True(t, cert.IsCA)
	assert.Equal(t, 0, cert.MaxPathLen)
	assert.True(t, cert.MaxPathLenZero, "the intermediate must not sign further CAs")
	assert.Equal(t, testCN, cert.Subject.CommonName)
	assert.True(t, key.PublicKey.Equal(cert.PublicKey))
	assert.Equal(t, x509.ECDSAWithSHA384, cert.SignatureAlgorithm)
	assert.WithinDuration(t, time.Now().Add(24*time.Hour), cert.NotAfter, time.Hour)
}

func TestOpenBaoRefuses(t *testing.T) {
	b := startBao(t)
	ctx := context.Background()
	login := func(t *testing.T, c *Client, audience string) (string, error) {
		t.Helper()
		return c.Login(ctx, "nvke-jwt", testRole, b.jwt(t, audience))
	}

	tests := []struct {
		name       string
		run        func(t *testing.T) error
		wantStatus int
	}{
		{
			name: "login with another audience",
			run: func(t *testing.T) error {
				_, err := login(t, b.client(t, testNamespace), "nvke-controller")
				return err
			},
			wantStatus: http.StatusBadRequest,
		},
		{
			name: "login outside the namespace",
			run: func(t *testing.T) error {
				_, err := login(t, b.client(t, ""), testAudience)
				return err
			},
			wantStatus: http.StatusForbidden,
		},
		{
			name: "signing through an issuer the policy does not name",
			run: func(t *testing.T) error {
				c := b.client(t, testNamespace)
				token, err := login(t, c, testAudience)
				require.NoError(t, err)
				_, err = c.SignIntermediate(ctx, token, SignRequest{PKIMount: "nvke-pki", IssuerRef: "default", CSRPEM: "x", CommonName: testCN, TTL: time.Hour})
				return err
			},
			wantStatus: http.StatusForbidden,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.run(t)

			var vaultErr *Error
			require.ErrorAs(t, err, &vaultErr, "%v", err)
			assert.Equal(t, tt.wantStatus, vaultErr.Status, fmt.Sprint(vaultErr))
			assert.False(t, vaultErr.Retryable())
		})
	}
}
