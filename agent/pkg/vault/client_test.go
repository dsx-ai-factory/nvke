// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vault

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeVault serves handler over TLS and returns a client that trusts only its certificate.
func fakeVault(t *testing.T, namespace string, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewTLSServer(handler)
	t.Cleanup(srv.Close)
	c, err := New(Config{Address: srv.URL, Namespace: namespace, CAPEM: serverCAPEM(srv), Timeout: 5 * time.Second})
	require.NoError(t, err)
	return c
}

func serverCAPEM(srv *httptest.Server) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}

func TestNewRefuses(t *testing.T) {
	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{name: "http", cfg: Config{Address: "http://vault:8200", Timeout: time.Second}, wantErr: "must be https"},
		{name: "no host", cfg: Config{Address: "https://", Timeout: time.Second}, wantErr: "must be https"},
		{name: "user info", cfg: Config{Address: "https://u:p@vault", Timeout: time.Second}, wantErr: "must be https"},
		{name: "path", cfg: Config{Address: "https://vault/v1", Timeout: time.Second}, wantErr: "must be https"},
		{name: "query", cfg: Config{Address: "https://vault?x=1", Timeout: time.Second}, wantErr: "must be https"},
		{name: "no timeout", cfg: Config{Address: "https://vault"}, wantErr: "timeout must be positive"},
		{name: "CA without certificates", cfg: Config{Address: "https://vault", Timeout: time.Second, CAPEM: []byte("x")}, wantErr: "holds no certificate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := New(tt.cfg)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestLogin(t *testing.T) {
	var got struct {
		path, namespace, token, request string
		body                            map[string]string
	}
	c := fakeVault(t, "nvke", func(w http.ResponseWriter, r *http.Request) {
		got.path, got.namespace, got.token, got.request = r.URL.Path, r.Header.Get("X-Vault-Namespace"), r.Header.Get("X-Vault-Token"), r.Header.Get("X-Vault-Request")
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&got.body))
		_, _ = io.WriteString(w, `{"auth":{"client_token":"s.token"}}`)
	})

	token, err := c.Login(context.Background(), "nvke-jwt", "nvke-cluster-abc", "a.jwt.value")

	require.NoError(t, err)
	assert.Equal(t, "s.token", token)
	assert.Equal(t, "/v1/auth/nvke-jwt/login", got.path)
	assert.Equal(t, "nvke", got.namespace)
	assert.Empty(t, got.token, "a login carries no token")
	assert.Equal(t, "true", got.request)
	assert.Equal(t, map[string]string{"role": "nvke-cluster-abc", "jwt": "a.jwt.value"}, got.body)
}

func TestLoginFailures(t *testing.T) {
	tests := []struct {
		name          string
		status        int
		body          string
		wantErr       string
		wantRetryable *bool
	}{
		{name: "denied", status: 400, body: `{"errors":["error validating token: invalid audience (aud) claim"]}`, wantErr: "http 400: error validating token", wantRetryable: ptr(false)},
		{name: "forbidden", status: 403, body: `{"errors":["permission denied"]}`, wantErr: "http 403: permission denied", wantRetryable: ptr(false)},
		{name: "sealed", status: 503, body: `{"errors":["Vault is sealed"]}`, wantErr: "http 503", wantRetryable: ptr(true)},
		{name: "rate limited", status: 429, body: ``, wantErr: "http 429", wantRetryable: ptr(true)},
		{name: "no token in a 200", status: 200, body: `{"auth":null}`, wantErr: "holds no token"},
		{name: "not JSON", status: 200, body: `<html>`, wantErr: "decoding vault login response"},
		{name: "redirect is not followed", status: 307, body: ``, wantErr: "http 307", wantRetryable: ptr(false)},
		{name: "oversized", status: 200, body: strings.Repeat("x", maxResponseSize+1), wantErr: "exceeds"},
		{name: "oversized error keeps its status", status: 503, body: strings.Repeat("x", maxResponseSize+1), wantErr: "http 503", wantRetryable: ptr(true)},
		{name: "oversized rate limit keeps its status", status: 429, body: strings.Repeat("x", maxResponseSize+1), wantErr: "http 429", wantRetryable: ptr(true)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := fakeVault(t, "", func(w http.ResponseWriter, _ *http.Request) {
				if tt.status == 307 {
					w.Header().Set("Location", "https://elsewhere.invalid/v1/auth/nvke-jwt/login")
				}
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.body)
			})

			_, err := c.Login(context.Background(), "nvke-jwt", "role", "secret.jwt.value")

			require.ErrorContains(t, err, tt.wantErr)
			assert.NotContains(t, err.Error(), "secret.jwt.value")
			if tt.wantRetryable != nil {
				var vaultErr *Error
				require.ErrorAs(t, err, &vaultErr)
				assert.Equal(t, *tt.wantRetryable, vaultErr.Retryable())
			}
		})
	}
}

func TestLoginRefuses(t *testing.T) {
	tests := []struct {
		name, mount, role, jwt, wantErr string
	}{
		{name: "empty JWT", mount: "nvke-jwt", role: "role", wantErr: "jwt is empty"},
		{name: "dot-dot mount", mount: "../sys", role: "role", jwt: "jwt", wantErr: "invalid vault"},
		{name: "role with dot-dot segments", mount: "nvke-jwt", role: "role/../../x", jwt: "jwt", wantErr: "invalid vault"},
	}
	c := fakeVault(t, "", func(http.ResponseWriter, *http.Request) { t.Error("no request may be sent") })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := c.Login(context.Background(), tt.mount, tt.role, tt.jwt)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestRefusesAnotherServersCertificate(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	// Trust only a CA unrelated to the server's certificate.
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "unrelated CA"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	require.NoError(t, err)
	c, err := New(Config{Address: srv.URL, CAPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), Timeout: 5 * time.Second})
	require.NoError(t, err)

	_, err = c.Login(context.Background(), "nvke-jwt", "role", "jwt")

	assert.ErrorContains(t, err, "certificate")
}

func TestSignIntermediate(t *testing.T) {
	var path, token string
	var body map[string]any
	response := `{"data":{"certificate":"CERT","issuing_ca":"ROOT","ca_chain":["CERT","ROOT"]}}`
	c := fakeVault(t, "", func(w http.ResponseWriter, r *http.Request) {
		path, token = r.URL.Path, r.Header.Get("X-Vault-Token")
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		_, _ = io.WriteString(w, response)
	})

	raw, err := c.SignIntermediate(context.Background(), "s.token", SignRequest{
		PKIMount: "nvke-pki", IssuerRef: "nvke-root", CSRPEM: "CSR", CommonName: "kubernetes-ca abc", TTL: 90 * time.Minute,
	})

	require.NoError(t, err)
	assert.Equal(t, response, string(raw), "the response is returned as it came, for the caller to store")
	assert.Equal(t, "/v1/nvke-pki/issuer/nvke-root/sign-intermediate", path)
	assert.Equal(t, "s.token", token)
	assert.Equal(t, map[string]any{
		"csr": "CSR", "common_name": "kubernetes-ca abc", "ttl": "5400s", "format": "pem", "max_path_length": float64(0), "use_csr_values": false,
	}, body)
	signed, err := ParseSignResponse(raw)
	require.NoError(t, err)
	assert.Equal(t, Signed{CertificatePEM: "CERT", IssuingCAPEM: "ROOT"}, signed)
}

func TestSignIntermediateRefuses(t *testing.T) {
	valid := SignRequest{PKIMount: "nvke-pki", IssuerRef: "nvke-root", CSRPEM: "CSR", CommonName: "cn", TTL: time.Hour}
	tests := []struct {
		name    string
		token   string
		mutate  func(*SignRequest)
		wantErr string
	}{
		{name: "no token", mutate: func(*SignRequest) {}, wantErr: "token is empty"},
		{name: "dot-dot mount", token: "t", mutate: func(r *SignRequest) { r.PKIMount = "../sys" }, wantErr: "invalid vault"},
		{name: "issuer with a slash prefix", token: "t", mutate: func(r *SignRequest) { r.IssuerRef = "/nvke-root" }, wantErr: "invalid vault"},
		{name: "issuer with a query", token: "t", mutate: func(r *SignRequest) { r.IssuerRef = "nvke-root?x" }, wantErr: "invalid vault"},
		{name: "no CSR", token: "t", mutate: func(r *SignRequest) { r.CSRPEM = "" }, wantErr: "needs a CSR"},
		{name: "no common name", token: "t", mutate: func(r *SignRequest) { r.CommonName = "" }, wantErr: "needs a CSR and a common name"},
		{name: "TTL under a second", token: "t", mutate: func(r *SignRequest) { r.TTL = time.Millisecond }, wantErr: "under a second"},
	}
	c := fakeVault(t, "", func(http.ResponseWriter, *http.Request) { t.Error("no request may be sent") })
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := valid
			tt.mutate(&req)
			_, err := c.SignIntermediate(context.Background(), tt.token, req)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestParseSignResponseRefuses(t *testing.T) {
	tests := []struct {
		name, raw, wantErr string
	}{
		{name: "no data", raw: `{}`, wantErr: "lacks the certificate or its issuer"},
		{name: "no issuing CA", raw: `{"data":{"certificate":"CERT"}}`, wantErr: "lacks the certificate or its issuer"},
		{name: "no certificate", raw: `{"data":{"issuing_ca":"ROOT"}}`, wantErr: "lacks the certificate or its issuer"},
		{name: "not JSON", raw: `nope`, wantErr: "decoding vault sign response"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseSignResponse([]byte(tt.raw))
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func ptr[T any](v T) *T { return &v }
