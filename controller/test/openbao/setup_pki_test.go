//go:build openbao_integration

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package openbao

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api/testutil/oidc"
)

// controllerSubject is the controller's SPIFFE ID, the only subject its login role accepts.
const controllerSubject = "spiffe://example.test/nvke-service/nvke-controller"

// startIssuer starts a JWKS issuer for the length of the test: OpenBao fetches the JWKS when the script writes the
// JWT config. It returns the issuer, which signs the test's JWTs, and the script's flags that point at it.
func startIssuer(t *testing.T) (*oidc.Server, []string) {
	t.Helper()
	jwks, err := oidc.Start(oidc.Config{Audience: "nvke:pki:controller"})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, jwks.Close()) })
	caFile := filepath.Join(t.TempDir(), "jwks-ca.pem")
	require.NoError(t, os.WriteFile(caFile, jwks.CAPEM(), 0o600))
	return jwks, []string{
		"--jwks-url", jwks.IssuerURL() + "/keys",
		"--jwks-ca-file", caFile,
		"--jwt-bound-issuer", jwks.IssuerURL(),
		"--jwt-subject-for-nvke-controller", controllerSubject,
	}
}

// vaultEnv is the environment of a run against s with its root token, in the namespace nvke.
func vaultEnv(s *server) map[string]string {
	env := map[string]string{"VAULT_ADDR": s.url(), "VAULT_TOKEN": s.rootToken, "VAULT_NAMESPACE": "nvke"}
	if s.caFile != "" {
		env["VAULT_CACERT"] = s.caFile
	}
	return env
}

// runSetup runs the script against s with the root token and a new issuer's flags.
func runSetup(t *testing.T, s *server) {
	t.Helper()
	_, args := startIssuer(t)
	runScript(t, vaultEnv(s), args...)
}

// rootCert returns the certificate of the issuer nvke-root.
func rootCert(t *testing.T, s *server) *x509.Certificate {
	t.Helper()
	der := s.do(t, s.rootToken, "nvke", http.MethodGet, "nvke-pki/issuer/nvke-root/der", nil)
	require.Equal(t, http.StatusOK, der.status, string(der.raw))
	cert, err := x509.ParseCertificate(der.raw)
	require.NoError(t, err)
	return cert
}

func TestSetupCreatesRoot(t *testing.T) {
	s := startServer(t)

	runSetup(t, s)

	cert := rootCert(t, s)
	assert.Equal(t, "NVKE cluster root CA", cert.Subject.CommonName)
	assert.True(t, cert.IsCA)
	assert.Equal(t, 1, cert.MaxPathLen)
	assert.WithinDuration(t, time.Now().Add(10*365*24*time.Hour), cert.NotAfter, time.Hour)
	// CNSA 1.0: P-384 roots, signed with SHA-384.
	key, ok := cert.PublicKey.(*ecdsa.PublicKey)
	require.True(t, ok, "root key is %T, want ECDSA", cert.PublicKey)
	assert.Equal(t, elliptic.P384(), key.Curve)
	assert.Equal(t, x509.ECDSAWithSHA384, cert.SignatureAlgorithm)
}

func TestSetupIsIdempotent(t *testing.T) {
	s := startServer(t)

	runSetup(t, s)
	first := rootCert(t, s)
	runSetup(t, s)

	assert.Equal(t, first.Raw, rootCert(t, s).Raw)
	issuers := s.do(t, s.rootToken, "nvke", "LIST", "nvke-pki/issuers", nil)
	assert.Len(t, issuers.data["keys"], 1)
}

// assertRootUntouched fails if the script mounted nvke-pki in the root namespace.
func assertRootUntouched(t *testing.T, s *server) {
	t.Helper()
	mount := s.do(t, s.rootToken, "", http.MethodGet, "sys/mounts/nvke-pki", nil)
	assert.NotEqual(t, http.StatusOK, mount.status, "nvke-pki was mounted in the root namespace")
}

// TestSetupRefusesRootNamespace covers the VAULT_NAMESPACE values that OpenBao resolves to the root namespace.
func TestSetupRefusesRootNamespace(t *testing.T) {
	s := startServer(t)
	_, args := startIssuer(t)

	for _, ns := range []string{"", "/", "//", " ", "root", "/root/"} {
		t.Run("namespace "+strconv.Quote(ns), func(t *testing.T) {
			env := vaultEnv(s)
			env["VAULT_NAMESPACE"] = ns
			output, err := execScript(t, env, args...)
			require.Error(t, err, "output:\n%s", output)
			assert.Contains(t, string(output), "VAULT_NAMESPACE must name the NVKE namespace")
		})
	}
	assertRootUntouched(t, s)
}

// TestSetupIgnoresBaoNamespace covers an inherited BAO_NAMESPACE, which bao reads before VAULT_NAMESPACE: empty, it
// would send every write to the root namespace.
func TestSetupIgnoresBaoNamespace(t *testing.T) {
	s := startServer(t)
	_, args := startIssuer(t)
	env := vaultEnv(s)
	env["BAO_NAMESPACE"] = ""

	runScript(t, env, args...)

	rootCert(t, s)
	assertRootUntouched(t, s)
}

// TestSetupTunesExistingMount covers a PKI mount someone created beforehand, with the default 768h max_lease_ttl that
// would cap the root at 32 days.
func TestSetupTunesExistingMount(t *testing.T) {
	s := startServer(t)
	mounted := s.do(t, s.rootToken, "nvke", http.MethodPost, "sys/mounts/nvke-pki", map[string]any{"type": "pki"})
	require.Equal(t, http.StatusNoContent, mounted.status, string(mounted.raw))

	runSetup(t, s)

	assert.WithinDuration(t, time.Now().Add(10*365*24*time.Hour), rootCert(t, s).NotAfter, time.Hour)
}
