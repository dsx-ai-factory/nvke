// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"

	"github.com/dsx-ai-factory/nvke/agent/pkg/dsxidentity"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllerconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

const (
	testVaultIssuerID = "0b9d2a4e-6c1f-4e8a-9d3b-7f2c5a1e8b40"
	testControllerJWT = "controller.jwt.svid"
)

// vaultCall is one request the fake Vault received.
type vaultCall struct {
	Method, Path, Namespace, Token string
	Body                           map[string]any
}

// fakeClusterVault is an https Vault that records requests and answers them with status, or with a login token.
type fakeClusterVault struct {
	srv *httptest.Server

	mu     sync.Mutex
	calls  []vaultCall
	status map[string]int
}

func newFakeClusterVault(t *testing.T) *fakeClusterVault {
	t.Helper()
	f := &fakeClusterVault{status: map[string]int{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := vaultCall{Method: r.Method, Path: r.URL.Path, Namespace: r.Header.Get("X-Vault-Namespace"), Token: r.Header.Get("X-Vault-Token")}
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		if len(raw) > 0 {
			assert.NoError(t, json.Unmarshal(raw, &call.Body))
		}
		f.mu.Lock()
		f.calls = append(f.calls, call)
		status, set := f.status[r.Method+" "+r.URL.Path]
		f.mu.Unlock()
		if !set {
			status = http.StatusNoContent
			if r.URL.Path == "/v1/auth/nvke-jwt/login" {
				status = http.StatusOK
			}
		}
		w.WriteHeader(status)
		switch {
		case status == http.StatusOK && r.URL.Path == "/v1/auth/nvke-jwt/login":
			_, _ = io.WriteString(w, `{"auth":{"client_token":"s.controller"}}`)
		case status >= 400:
			_, _ = io.WriteString(w, `{"errors":["refused by the fake"]}`)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeClusterVault) respond(method, path string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status[method+" /v1/"+path] = status
}

func (f *fakeClusterVault) recorded() []vaultCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]vaultCall(nil), f.calls...)
}

func (f *fakeClusterVault) pki() controllerconfig.PKIConfig {
	return controllerconfig.PKIConfig{
		Enabled: true,
		Vault: controllerconfig.PKIVaultConfig{
			Address:      f.srv.URL,
			Namespace:    "nvke",
			CABundle:     string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})),
			JWTAuthMount: "nvke-jwt",
			PKIMount:     "nvke-pki",
		},
		RootIssuerID:    testVaultIssuerID,
		AgentAudience:   "nvke:pki:agent",
		ControllerLogin: controllerconfig.PKIControllerLoginConfig{Role: "nvke-controller", Audience: "nvke:pki:controller"},
	}
}

// externalPKICluster returns a cluster pinned to the fake Vault's namespace.
func externalPKICluster() db.Cluster {
	id := uuid.New()
	name := db.ClusterVaultNamePrefix + id.String()
	return db.Cluster{ID: id, ExternalPKI: &db.ClusterExternalPKI{
		VaultNamespace: "nvke",
		JWTAuthMount:   "nvke-jwt",
		PKIMount:       "nvke-pki",
		RootIssuerID:   testVaultIssuerID,
		AgentAudience:  "nvke:pki:agent",
		VaultRole:      name,
		VaultPolicy:    name,
		CATTLSeconds:   86400,
	}}
}

// vaultAccessActivities returns activities that reach the fake Vault, find cluster in the database, and log in with
// a fixed JWT-SVID for the audience they ask for.
func vaultAccessActivities(t *testing.T, f *fakeClusterVault, cluster db.Cluster, cfg config.Config) *Activities {
	t.Helper()
	mockDB := &testutil.MockDB{}
	mockDB.On("GetCluster", mock.Anything, cluster.ID).Return(cluster, nil)
	a := NewActivities(cfg, mockDB, nil, nil, "example.test", nil, "", WithPKI(f.pki()))
	a.fetchJWTSVID = func(_ context.Context, audience string) (string, error) {
		assert.Equal(t, "nvke:pki:controller", audience)
		return testControllerJWT, nil
	}
	return a
}

func loginCall() vaultCall {
	return vaultCall{
		Method: http.MethodPost, Path: "/v1/auth/nvke-jwt/login", Namespace: "nvke",
		Body: map[string]any{"role": "nvke-controller", "jwt": testControllerJWT},
	}
}

func TestEnsureClusterVaultAccessWritesPolicyThenRole(t *testing.T) {
	tests := []struct {
		name        string
		tlsJWT      config.TLSJWTConfig
		wantSubject string
	}{
		{
			name:        "SPIFFE mTLS agents present their JWT-SVIDs",
			wantSubject: "spiffe://example.test/cp-node-agent/cluster/%s/bm/*",
		},
		{
			name:        "TLS-JWT agents present exchanged DSX identity tokens",
			tlsJWT:      config.TLSJWTConfig{Enabled: true, CPNodeAgentSubjectTrustDomain: "t1.r1.cp-node-agent.p1"},
			wantSubject: "spiffe://t1.r1.cp-node-agent.p1/cluster/%s/bm/*",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeClusterVault(t)
			cluster := externalPKICluster()
			a := vaultAccessActivities(t, f, cluster, config.Config{NodeAgent: config.NodeAgentConfig{TLSJWT: tt.tlsJWT}})
			name := cluster.ExternalPKI.VaultRole

			require.NoError(t, a.ensureClusterVaultAccess(context.Background(), cluster.ID))
			// A rerun writes the same thing again: the controller cannot read what is there.
			require.NoError(t, a.ensureClusterVaultAccess(context.Background(), cluster.ID))

			once := []vaultCall{
				loginCall(),
				{
					Method: http.MethodPut, Path: "/v1/sys/policies/acl/" + name, Namespace: "nvke", Token: "s.controller",
					Body: map[string]any{"policy": fmt.Sprintf(`path "nvke-pki/issuer/%s/sign-intermediate" {
  capabilities = ["update"]
  required_parameters = ["csr", "common_name", "ttl", "format", "max_path_length", "use_csr_values"]
  allowed_parameters = {
    "csr" = []
    "common_name" = ["%s-kubernetes-ca", "%s-etcd-ca", "%s-front-proxy-ca"]
    "ttl" = ["86400s"]
    "format" = ["pem"]
    "max_path_length" = ["0"]
    "use_csr_values" = [false]
  }
}
`, testVaultIssuerID, cluster.ID, cluster.ID, cluster.ID)},
				},
				{
					Method: http.MethodPost, Path: "/v1/auth/nvke-jwt/role/" + name, Namespace: "nvke", Token: "s.controller",
					Body: map[string]any{
						"role_type":               "jwt",
						"user_claim":              "sub",
						"bound_claims_type":       "glob",
						"bound_claims":            map[string]any{"sub": fmt.Sprintf(tt.wantSubject, cluster.ID)},
						"bound_audiences":         "nvke:pki:agent",
						"token_policies":          name,
						"token_no_default_policy": true,
						"token_ttl":               "5m",
						"token_max_ttl":           "5m",
					},
				},
			}
			assert.Equal(t, append(once, once...), f.recorded())
		})
	}
}

func TestDeleteClusterVaultAccessDeletesRoleThenPolicy(t *testing.T) {
	tests := []struct {
		name   string
		status int
		pkiOff bool
	}{
		{name: "both exist", status: http.StatusNoContent},
		{name: "both already gone", status: http.StatusNotFound},
		// pki.enabled only stops new clusters from asking for external PKI; existing ones are still cleaned up.
		{name: "pki is off in the configuration", status: http.StatusNoContent, pkiOff: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeClusterVault(t)
			cluster := externalPKICluster()
			name := cluster.ExternalPKI.VaultRole
			f.respond(http.MethodDelete, "auth/nvke-jwt/role/"+name, tt.status)
			f.respond(http.MethodDelete, "sys/policies/acl/"+name, tt.status)
			a := vaultAccessActivities(t, f, cluster, config.Config{})
			if tt.pkiOff {
				a.pki.Enabled = false
			}

			require.NoError(t, a.deleteClusterVaultAccess(context.Background(), cluster.ID))

			assert.Equal(t, []vaultCall{
				loginCall(),
				{Method: http.MethodDelete, Path: "/v1/auth/nvke-jwt/role/" + name, Namespace: "nvke", Token: "s.controller"},
				{Method: http.MethodDelete, Path: "/v1/sys/policies/acl/" + name, Namespace: "nvke", Token: "s.controller"},
			}, f.recorded())
		})
	}
}

func TestClusterVaultAccessWithoutExternalPKIDoesNothing(t *testing.T) {
	f := newFakeClusterVault(t)
	cluster := externalPKICluster()
	cluster.ExternalPKI = nil
	a := vaultAccessActivities(t, f, cluster, config.Config{})
	a.pki = controllerconfig.PKIConfig{} // Even with pki off, a cluster without external PKI needs nothing.

	require.NoError(t, a.ensureClusterVaultAccess(context.Background(), cluster.ID))
	require.NoError(t, a.deleteClusterVaultAccess(context.Background(), cluster.ID))
	assert.Empty(t, f.recorded())
}

func TestClusterVaultAccessErrors(t *testing.T) {
	type setup struct {
		f       *fakeClusterVault
		a       *Activities
		cluster db.Cluster
	}
	tests := []struct {
		name          string
		prepare       func(s *setup)
		delete        bool
		wantErr       string
		wantRetryable bool
	}{
		{
			name: "the role write is denied",
			prepare: func(s *setup) {
				s.f.respond(http.MethodPost, "auth/nvke-jwt/role/"+s.cluster.ExternalPKI.VaultRole, http.StatusForbidden)
			},
			wantErr: "http 403: refused by the fake",
		},
		{
			name: "Vault is sealed",
			prepare: func(s *setup) {
				s.f.respond(http.MethodPut, "sys/policies/acl/"+s.cluster.ExternalPKI.VaultPolicy, http.StatusServiceUnavailable)
			},
			wantErr:       "http 503",
			wantRetryable: true,
		},
		{
			name:          "Vault is rate limiting",
			prepare:       func(s *setup) { s.f.respond(http.MethodPost, "auth/nvke-jwt/login", http.StatusTooManyRequests) },
			wantErr:       "http 429",
			wantRetryable: true,
		},
		{
			name:    "the controller's login is refused",
			prepare: func(s *setup) { s.f.respond(http.MethodPost, "auth/nvke-jwt/login", http.StatusBadRequest) },
			wantErr: "logging in to vault as nvke-jwt/nvke-controller",
		},
		{
			name: "the policy delete is denied",
			prepare: func(s *setup) {
				s.f.respond(http.MethodDelete, "sys/policies/acl/"+s.cluster.ExternalPKI.VaultPolicy, http.StatusForbidden)
			},
			delete:  true,
			wantErr: "deleting vault policy",
		},
		{
			name:          "Vault cannot be reached",
			prepare:       func(s *setup) { s.f.srv.Close() },
			wantErr:       "calling vault",
			wantRetryable: true,
		},
		{
			name: "the workload API has no JWT-SVID yet",
			prepare: func(s *setup) {
				s.a.fetchJWTSVID = func(context.Context, string) (string, error) { return "", errors.New("no identity issued") }
			},
			wantErr:       "no identity issued",
			wantRetryable: true,
		},
		{
			name:    "no Vault address in the configuration",
			prepare: func(s *setup) { s.a.pki.Vault.Address = "" },
			delete:  true,
			wantErr: "pki.vault.address is empty in nvke-controller-config",
		},
		{
			name: "TLS-JWT without the cp-node-agent trust domain",
			prepare: func(s *setup) {
				s.a.cfg.NodeAgent.TLSJWT = config.TLSJWTConfig{Enabled: true}
			},
			wantErr: "nodeAgent.tlsJWT.cpNodeAgentSubjectTrustDomain",
		},
		{
			name:    "a role that is not the cluster's own",
			prepare: func(s *setup) { s.cluster.ExternalPKI.VaultRole = db.ClusterVaultNamePrefix + uuid.NewString() },
			delete:  true,
			wantErr: "want both",
		},
		{
			name:    "a pinned mount Vault would refuse",
			prepare: func(s *setup) { s.cluster.ExternalPKI.PKIMount = "../sys" },
			wantErr: "invalid vault",
		},
		{
			name:    "no positive pinned CA TTL",
			prepare: func(s *setup) { s.cluster.ExternalPKI.CATTLSeconds = 0 },
			wantErr: "non-positive CA TTL",
		},
		{
			name:    "no pinned namespace",
			prepare: func(s *setup) { s.cluster.ExternalPKI.VaultNamespace = "" },
			wantErr: "no Vault namespace pinned",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeClusterVault(t)
			cluster := externalPKICluster()
			s := &setup{f: f, cluster: cluster}
			s.a = vaultAccessActivities(t, f, cluster, config.Config{})
			tt.prepare(s)

			var err error
			if tt.delete {
				err = s.a.deleteClusterVaultAccess(context.Background(), cluster.ID)
			} else {
				err = s.a.ensureClusterVaultAccess(context.Background(), cluster.ID)
			}

			require.ErrorContains(t, err, tt.wantErr)
			var appErr *temporal.ApplicationError
			if tt.wantRetryable {
				if errors.As(err, &appErr) {
					assert.False(t, appErr.NonRetryable(), "a retry can help: %v", err)
				}
				return
			}
			require.ErrorAs(t, err, &appErr)
			assert.True(t, appErr.NonRetryable(), "a retry cannot help: %v", err)
			assert.Equal(t, errTypeClusterVaultAccess, appErr.Type())
		})
	}
}

// fakeExchanger is a DSX Identity exchange that maps one subject token to one DSX identity token.
type fakeExchanger struct {
	subject, token string
	err            error
}

func (e fakeExchanger) Exchange(_ context.Context, subject string) (dsxidentity.Token, error) {
	if e.err != nil {
		return dsxidentity.Token{}, e.err
	}
	if subject != e.subject {
		return dsxidentity.Token{}, errors.New("unexpected subject token")
	}
	return dsxidentity.Token{Value: e.token}, nil
}

func TestControllerVaultJWT(t *testing.T) {
	tests := []struct {
		name          string
		exchangeURL   string
		exchanger     dsxidentity.Exchanger
		factoryErr    error
		want          string
		wantErr       string
		wantRetryable bool
	}{
		{name: "no exchange URL presents the JWT-SVID", want: testControllerJWT},
		{
			name:        "an exchange URL presents the DSX identity token",
			exchangeURL: "https://identity.example.test/exchange",
			exchanger:   fakeExchanger{subject: testControllerJWT, token: "dsx.identity.token"},
			want:        "dsx.identity.token",
		},
		{
			name:          "a failed exchange is retried",
			exchangeURL:   "https://identity.example.test/exchange",
			exchanger:     fakeExchanger{err: errors.New("dsx identity exchange returned http 503")},
			wantErr:       "http 503",
			wantRetryable: true,
		},
		{
			name:        "an empty DSX identity token",
			exchangeURL: "https://identity.example.test/exchange",
			exchanger:   fakeExchanger{subject: testControllerJWT},
			wantErr:     "empty token",
			// Exchange clients refuse an empty token themselves; this guards a client that does not.
			wantRetryable: true,
		},
		{
			name:        "an exchange client that cannot be built",
			exchangeURL: "https://identity.example.test/exchange",
			factoryErr:  errors.New("bad url"),
			wantErr:     "creating the dsx identity exchange client",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := &Activities{pki: controllerconfig.PKIConfig{ControllerLogin: controllerconfig.PKIControllerLoginConfig{
				Role: "nvke-controller", Audience: "nvke:pki:controller", ExchangeURL: tt.exchangeURL,
			}}}
			a.fetchJWTSVID = func(context.Context, string) (string, error) { return testControllerJWT, nil }
			a.newDSXExchanger = func(url string) (dsxidentity.Exchanger, error) {
				assert.Equal(t, tt.exchangeURL, url)
				return tt.exchanger, tt.factoryErr
			}

			got, err := a.controllerVaultJWT(context.Background())

			if tt.wantErr == "" {
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
			var appErr *temporal.ApplicationError
			assert.Equal(t, !tt.wantRetryable, errors.As(err, &appErr) && appErr.NonRetryable())
		})
	}
}
