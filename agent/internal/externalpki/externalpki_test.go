// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package externalpki

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/agent/internal/castore"
	"github.com/dsx-ai-factory/nvke/agent/internal/tlsjwt"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

const uuid = "4f6c1c1e-0000-4000-8000-000000000001"

// fakeVault signs CSRs as intermediates under its own root, the way Vault's sign-intermediate does.
type fakeVault struct {
	srv     *httptest.Server
	root    *x509.Certificate
	rootKey *ecdsa.PrivateKey
	rootPEM string

	mu         sync.Mutex
	logins     int
	token      string              // the token Vault accepts, from the latest login
	signs      map[string]int      // by common name
	failSign   map[string]failure  // by common name
	commonName func(string) string // the common name Vault puts in the certificate
	notBefore  time.Time
	onInjected func() // called as each injected sign failure is about to be answered
}

// failure is an HTTP status Vault answers a sign request with, times times, or always when times is negative. With
// expireToken, the token expires too, as if Vault were down past its TTL. With truncate, Vault answers 200 and the
// connection drops partway through the body.
type failure struct {
	status, times int
	expireToken   bool
	truncate      bool
}

func TestMain(m *testing.M) {
	retryWait, maxRetryWait = time.Millisecond, 20*time.Millisecond
	os.Exit(m.Run())
}

func newFakeVault(t *testing.T) *fakeVault {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "NVKE root"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	require.NoError(t, err)
	root, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	v := &fakeVault{
		root: root, rootKey: key, rootPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		signs: map[string]int{}, failSign: map[string]failure{}, commonName: func(cn string) string { return cn },
		notBefore: time.Now().Add(-30 * time.Second),
	}
	v.srv = httptest.NewTLSServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.srv.Close)
	return v
}

func (v *fakeVault) serve(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, `{"errors":["bad body"]}`, http.StatusBadRequest)
		return
	}
	switch {
	case r.URL.Path == "/v1/auth/nvke-jwt/login":
		if body["jwt"] != "agent.jwt" || body["role"] != "nvke-cluster-"+uuid {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
			return
		}
		v.logins++
		v.token = fmt.Sprintf("s.token-%d", v.logins)
		writeJSON(w, map[string]any{"auth": map[string]any{"client_token": v.token}})
	case r.URL.Path == "/v1/nvke-pki/issuer/nvke-root/sign-intermediate" && v.token != "" && r.Header.Get("X-Vault-Token") == v.token:
		cn, _ := body["common_name"].(string)
		if f := v.failSign[cn]; f.times != 0 {
			if v.onInjected != nil {
				v.onInjected()
			}
			f.times--
			v.failSign[cn] = f
			if f.expireToken {
				v.token = ""
			}
			if f.truncate {
				w.Header().Set("Content-Length", "1000")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"data":`))
				return
			}
			w.WriteHeader(f.status)
			_, _ = w.Write([]byte(`{"errors":["injected"]}`))
			return
		}
		v.signs[cn]++
		block, _ := pem.Decode([]byte(body["csr"].(string)))
		csr, err := x509.ParseCertificateRequest(block.Bytes)
		if err != nil {
			http.Error(w, `{"errors":["bad csr"]}`, http.StatusBadRequest)
			return
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(int64(len(v.signs) + 100)), Subject: pkix.Name{CommonName: v.commonName(cn)},
			IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
			NotBefore: v.notBefore, NotAfter: time.Now().Add(time.Hour),
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, v.root, csr.PublicKey, v.rootKey)
		if err != nil {
			http.Error(w, `{"errors":["sign failed"]}`, http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"data": map[string]any{
			"certificate": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), "issuing_ca": v.rootPEM,
		}})
	default:
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
	}
}

func writeJSON(w http.ResponseWriter, v map[string]any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"errors":["encoding failed"]}`, http.StatusInternalServerError)
		return
	}
	_, _ = w.Write(data)
}

func (v *fakeVault) option() *pb.ExternalPKI {
	sum := sha512.Sum384(v.root.Raw)
	return &pb.ExternalPKI{
		VaultAddress:   v.srv.URL,
		VaultNamespace: "nvke",
		VaultCaPem:     string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: v.srv.Certificate().Raw})),
		JwtAuthMount:   "nvke-jwt",
		JwtRole:        "nvke-cluster-" + uuid,
		JwtAudience:    "nvke:pki:agent",
		PkiMount:       "nvke-pki",
		RootIssuerId:   "nvke-root",
		RootCertSha384: hex.EncodeToString(sum[:]),
		ClusterUuid:    uuid,
		CaTtlSeconds:   3600,
	}
}

func (v *fakeVault) signCount(cn string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.signs[cn]
}

func agentJWT(context.Context, string) (string, error) { return "agent.jwt", nil }

func cn(label string) string { return CommonName(uuid, label) }

// shortly is a context for a Provision expected to keep retrying until it ends. It leaves time for the first
// attempt to finish even on a loaded machine.
func shortly(t *testing.T) context.Context { return withTimeout(t, time.Second) }

// bounded is a context for a Provision expected to finish, so a regression to endless retrying fails the test
// instead of hanging it.
func bounded(t *testing.T) context.Context { return withTimeout(t, 10*time.Second) }

// untilRetried is a context for a Provision expected to keep retrying a sign request that Vault keeps failing. It
// ends when that request is sent a second time, so the first failure has been answered and recorded, however slow
// the machine is; bounded's limit still applies.
func untilRetried(t *testing.T, v *fakeVault) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(bounded(t))
	sent := 0
	v.mu.Lock()
	defer v.mu.Unlock()
	v.onInjected = func() {
		if sent++; sent == 2 {
			cancel()
		}
	}
	return ctx
}

func withTimeout(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

func readCert(t *testing.T, path string) *x509.Certificate {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	block, rest := pem.Decode(data)
	require.NotNil(t, block)
	assert.Empty(t, strings.TrimSpace(string(rest)), "the trust file holds only the intermediate, not the root")
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return cert
}

// requireGaveUp checks that Provision failed at once, without retrying until its context ended.
func requireGaveUp(t *testing.T, err error, contains string) {
	t.Helper()
	require.ErrorContains(t, err, contains)
	assert.NotErrorIs(t, err, context.DeadlineExceeded, "a failure that repeats is not retried")
}

func TestProvisionSignsTheThreeCAs(t *testing.T) {
	v := newFakeVault(t)
	dir := t.TempDir()

	require.NoError(t, Provision(bounded(t), v.option(), dir, agentJWT))

	for _, ca := range []struct{ path, label string }{
		{"ca", "kubernetes"}, {"etcd/ca", "etcd"}, {"front-proxy-ca", "front-proxy"},
	} {
		cert := readCert(t, filepath.Join(dir, ca.path+".crt"))
		assert.Equal(t, cn(ca.label), cert.Subject.CommonName)
		assert.NoError(t, cert.CheckSignatureFrom(v.root), "%s chains to the root", ca.path)
		keyPEM, err := os.ReadFile(filepath.Join(dir, ca.path+".key"))
		require.NoError(t, err)
		key, err := parseKey(keyPEM)
		require.NoError(t, err)
		assert.True(t, key.Public().(*ecdsa.PublicKey).Equal(cert.PublicKey), "%s.crt holds %s.key", ca.path, ca.path)
		assert.Equal(t, 1, v.signCount(cn(ca.label)))
	}
	assert.Equal(t, 1, v.logins, "one login signs all three")

	require.NoError(t, Provision(bounded(t), v.option(), dir, agentJWT), "a second run succeeds")
	assert.Equal(t, 1, v.logins, "and calls Vault no more")
	for _, label := range []string{"kubernetes", "etcd", "front-proxy"} {
		assert.Equal(t, 1, v.signCount(cn(label)))
	}
}

func TestProvisionRetriesUntilVaultAnswers(t *testing.T) {
	v := newFakeVault(t)
	dir := t.TempDir()
	v.failSign[cn("etcd")] = failure{status: http.StatusServiceUnavailable, times: 2}
	v.failSign[cn("front-proxy")] = failure{status: http.StatusTooManyRequests, times: 1}

	require.NoError(t, Provision(bounded(t), v.option(), dir, agentJWT))

	assert.Zero(t, v.failSign[cn("etcd")].times, "both failures were retried")
	for _, label := range []string{"kubernetes", "etcd", "front-proxy"} {
		assert.Equal(t, 1, v.signCount(cn(label)), "%s is signed once", label)
	}
	assert.Equal(t, 1, v.logins, "a retry keeps the Vault token")
}

func TestProvisionLogsInAgainWhenTheTokenExpires(t *testing.T) {
	v := newFakeVault(t)
	v.failSign[cn("etcd")] = failure{status: http.StatusServiceUnavailable, times: 1, expireToken: true}

	require.NoError(t, Provision(bounded(t), v.option(), t.TempDir(), agentJWT))

	assert.Equal(t, 2, v.logins, "the expired token is replaced once")
	for _, label := range []string{"kubernetes", "etcd", "front-proxy"} {
		assert.Equal(t, 1, v.signCount(cn(label)), "%s is signed once", label)
	}
}

func TestProvisionGivesUpOnAVaultCertificateThatDoesNotVerify(t *testing.T) {
	v := newFakeVault(t)
	opt := v.option()
	opt.VaultCaPem = v.rootPEM // a valid CA, but not the one that issued Vault's serving certificate

	err := Provision(shortly(t), opt, t.TempDir(), agentJWT)

	requireGaveUp(t, err, "certificate")
	assert.Equal(t, 0, v.logins)
}

func TestProvisionRetriesWhileTheJWTSourceIsNotReady(t *testing.T) {
	v := newFakeVault(t)
	calls := 0
	notYet := func(context.Context, string) (string, error) {
		if calls++; calls < 3 {
			return "", errors.New("no SVID yet")
		}
		return "agent.jwt", nil
	}

	require.NoError(t, Provision(bounded(t), v.option(), t.TempDir(), notYet))
	assert.Equal(t, 3, calls)
}

func TestProvisionStopsRetryingWhenItsContextEnds(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*fakeVault)
		ctx     func(*testing.T, *fakeVault) context.Context // shortly when nil
		jwt     func(context.Context, string) (string, error)
		wantErr string
	}{
		{
			name: "vault keeps failing",
			setup: func(v *fakeVault) {
				v.failSign[cn("kubernetes")] = failure{status: http.StatusServiceUnavailable, times: -1}
			},
			ctx:     untilRetried,
			wantErr: "http 503",
		},
		{
			name:    "vault unreachable",
			setup:   func(v *fakeVault) { v.srv.Close() },
			wantErr: "logging in to vault",
		},
		{
			name:    "no JWT",
			setup:   func(*fakeVault) {},
			jwt:     func(context.Context, string) (string, error) { return "", errors.New("no SVID yet") },
			wantErr: "no SVID yet",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := newFakeVault(t)
			opt := v.option()
			tt.setup(v)
			jwt := tt.jwt
			if jwt == nil {
				jwt = agentJWT
			}
			ctx := shortly(t)
			if tt.ctx != nil {
				ctx = tt.ctx(t, v)
			}

			err := Provision(ctx, opt, t.TempDir(), jwt)

			require.ErrorContains(t, err, tt.wantErr, "the last failure is reported")
			assert.ErrorIs(t, err, ctx.Err(), "Provision stopped because its context ended")
		})
	}
}

func TestProvisionResumesWithTheStoredKey(t *testing.T) {
	v := newFakeVault(t)
	dir := t.TempDir()
	v.failSign[cn("etcd")] = failure{status: http.StatusServiceUnavailable, times: -1}

	require.ErrorContains(t, Provision(untilRetried(t, v), v.option(), dir, agentJWT), "http 503")
	etcdKey, err := os.ReadFile(filepath.Join(dir, "etcd/ca.key"))
	require.NoError(t, err, "the key was stored before Vault was asked")

	v.mu.Lock()
	delete(v.failSign, cn("etcd"))
	v.mu.Unlock()
	require.NoError(t, Provision(bounded(t), v.option(), dir, agentJWT))
	assert.Equal(t, 1, v.signCount(cn("kubernetes")), "a stored CA is not signed again")
	assert.Equal(t, 1, v.signCount(cn("etcd")))
	key, err := parseKey(etcdKey)
	require.NoError(t, err)
	assert.True(t, key.Public().(*ecdsa.PublicKey).Equal(readCert(t, filepath.Join(dir, "etcd/ca.crt")).PublicKey),
		"the later run signs the key stored by the failed one")
}

func TestProvisionKeepsVaultsAnswerWhenTheClockIsBehind(t *testing.T) {
	v := newFakeVault(t)
	dir := t.TempDir()
	now = func() time.Time { return time.Now().Add(-time.Hour) }
	t.Cleanup(func() { now = time.Now })

	requireGaveUp(t, Provision(bounded(t), v.option(), dir, agentJWT), "fix the node's clock")
	_, err := castoreOpen(t, dir).VaultResponse(castore.KubernetesCA)
	require.NoError(t, err, "the response is kept: signing again would not help")

	now = time.Now
	require.NoError(t, Provision(bounded(t), v.option(), dir, agentJWT))
	assert.Equal(t, 1, v.signCount(cn("kubernetes")), "the stored answer is used once the clock is right")
}

func TestProvisionRejectsAndDiscardsABadCertificate(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*fakeVault, *pb.ExternalPKI)
		wantErr string
	}{
		{
			name:    "wrong common name",
			mutate:  func(v *fakeVault, _ *pb.ExternalPKI) { v.commonName = func(string) string { return "someone-else-ca" } },
			wantErr: "common name",
		},
		{
			name:    "root does not match the pin",
			mutate:  func(_ *fakeVault, opt *pb.ExternalPKI) { opt.RootCertSha384 = strings.Repeat("ab", 48) },
			wantErr: "root SHA-384",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := newFakeVault(t)
			dir := t.TempDir()
			opt := v.option()
			tt.mutate(v, opt)

			requireGaveUp(t, Provision(bounded(t), opt, dir, agentJWT), tt.wantErr)
			store := castoreOpen(t, dir)
			_, err := store.Cert(castore.KubernetesCA)
			require.Error(t, err, "nothing is installed")
			_, err = store.VaultResponse(castore.KubernetesCA)
			require.Error(t, err, "the rejected answer is moved aside")
			key, err := store.Key(castore.KubernetesCA)
			require.NoError(t, err, "the key stays")

			v.commonName = func(cn string) string { return cn }
			require.NoError(t, Provision(bounded(t), v.option(), dir, agentJWT), "once Vault is fixed, a later run succeeds")
			assert.Equal(t, 2, v.signCount(cn("kubernetes")))
			stored, err := parseKey(key)
			require.NoError(t, err)
			assert.True(t, stored.Public().(*ecdsa.PublicKey).Equal(readCert(t, filepath.Join(dir, "ca.crt")).PublicKey),
				"with the same key")
		})
	}
}

func TestProvisionGivesUpOnFailuresThatRepeat(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(*pb.ExternalPKI)
		jwt     func(context.Context, string) (string, error)
		wantErr string
	}{
		{
			name:    "login denied",
			mutate:  func(opt *pb.ExternalPKI) { opt.JwtRole = "another-role" },
			jwt:     agentJWT,
			wantErr: "http 403",
		},
		{
			name:    "signing denied",
			mutate:  func(opt *pb.ExternalPKI) { opt.RootIssuerId = "another-issuer" },
			jwt:     agentJWT,
			wantErr: "http 403",
		},
		{
			name:    "no JWT source",
			mutate:  func(*pb.ExternalPKI) {},
			wantErr: "no Vault JWT source",
		},
		{
			name:    "invalid option",
			mutate:  func(opt *pb.ExternalPKI) { opt.CaTtlSeconds = 0 },
			jwt:     agentJWT,
			wantErr: "CA TTL",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			v := newFakeVault(t)
			opt := v.option()
			tt.mutate(opt)

			err := Provision(shortly(t), opt, t.TempDir(), tt.jwt)

			requireGaveUp(t, err, tt.wantErr)
			assert.NotContains(t, err.Error(), "agent.jwt")
			assert.NotContains(t, err.Error(), "s.token")
		})
	}
}

func TestProvisionRetriesAnAnswerCutOffMidway(t *testing.T) {
	v := newFakeVault(t)
	v.failSign[cn("etcd")] = failure{times: 1, truncate: true}

	require.NoError(t, Provision(bounded(t), v.option(), t.TempDir(), agentJWT))

	assert.Zero(t, v.failSign[cn("etcd")].times, "the cut-off answer was retried")
	assert.Equal(t, 1, v.signCount(cn("etcd")))
}

func TestProvisionChecksStoredCAsAgainstThisRequest(t *testing.T) {
	v := newFakeVault(t)
	dir := t.TempDir()
	require.NoError(t, Provision(bounded(t), v.option(), dir, agentJWT))

	other := v.option()
	other.RootCertSha384 = strings.Repeat("ab", 48)
	requireGaveUp(t, Provision(bounded(t), other, dir, agentJWT), "does not verify against this request")
	assert.Equal(t, 1, v.signCount(cn("kubernetes")), "a stored CA is refused, not signed again")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "front-proxy-ca.crt"), []byte(v.rootPEM), 0o600))
	requireGaveUp(t, Provision(bounded(t), v.option(), dir, agentJWT), "not the certificate Vault issued")
}

func TestProvisionRefusesAnotherClustersDirectory(t *testing.T) {
	v := newFakeVault(t)
	dir := t.TempDir()
	_, err := castore.Open(dir, "11111111-2222-4333-8444-555555555555")
	require.NoError(t, err)

	requireGaveUp(t, Provision(bounded(t), v.option(), dir, agentJWT), "belongs to cluster")
	assert.Equal(t, 0, v.logins)
}

func TestValidate(t *testing.T) {
	v := newFakeVault(t)
	tests := []struct {
		name    string
		mutate  func(*pb.ExternalPKI)
		wantErr string
	}{
		{name: "valid", mutate: func(*pb.ExternalPKI) {}},
		{name: "no cluster UUID", mutate: func(o *pb.ExternalPKI) { o.ClusterUuid = "" }, wantErr: "not a UUID"},
		{name: "cluster name instead of UUID", mutate: func(o *pb.ExternalPKI) { o.ClusterUuid = "prod-1" }, wantErr: "not a UUID"},
		{name: "plain http address", mutate: func(o *pb.ExternalPKI) { o.VaultAddress = "http://vault:8200" }, wantErr: "https"},
		{name: "no namespace", mutate: func(o *pb.ExternalPKI) { o.VaultNamespace = "" }, wantErr: "namespace"},
		{name: "no JWT role", mutate: func(o *pb.ExternalPKI) { o.JwtRole = "" }, wantErr: "JWT auth mount, role and audience"},
		{name: "no audience", mutate: func(o *pb.ExternalPKI) { o.JwtAudience = "" }, wantErr: "JWT auth mount, role and audience"},
		{name: "no issuer", mutate: func(o *pb.ExternalPKI) { o.RootIssuerId = "" }, wantErr: "root issuer"},
		{name: "JWT mount Vault would refuse", mutate: func(o *pb.ExternalPKI) { o.JwtAuthMount = "bad name" }, wantErr: "invalid vault mount"},
		{name: "issuer Vault would refuse", mutate: func(o *pb.ExternalPKI) { o.RootIssuerId = "../root" }, wantErr: "invalid vault mount"},
		{
			name:    "controller audience",
			mutate:  func(o *pb.ExternalPKI) { o.JwtAudience = tlsjwt.ControllerAudience },
			wantErr: "is the controller's",
		},
		{name: "short pin", mutate: func(o *pb.ExternalPKI) { o.RootCertSha384 = "abcd" }, wantErr: "96 hex"},
		{name: "SHA-256 pin", mutate: func(o *pb.ExternalPKI) { o.RootCertSha384 = strings.Repeat("ab", 32) }, wantErr: "96 hex"},
		{name: "negative TTL", mutate: func(o *pb.ExternalPKI) { o.CaTtlSeconds = -1 }, wantErr: "CA TTL"},
		{name: "unparseable Vault CA", mutate: func(o *pb.ExternalPKI) { o.VaultCaPem = "nope" }, wantErr: "holds no certificate"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opt := v.option()
			tt.mutate(opt)
			err := Validate(opt)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
	assert.ErrorContains(t, Validate(nil), "missing")
}

func castoreOpen(t *testing.T, dir string) *castore.Store {
	t.Helper()
	s, err := castore.Open(dir, uuid)
	require.NoError(t, err)
	return s
}
