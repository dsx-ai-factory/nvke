// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package publicapi

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"flag"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/auth/authn"
	"github.com/dsx-ai-factory/nvke/auth/authz"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

func TestSurfaceActions(t *testing.T) {
	tenant, err := surfaceActions(Tenant().Registrations)
	require.NoError(t, err)
	require.Equal(t, "listClusters", tenant["GET /v1/clusters"])
	require.Equal(t, "getCluster", tenant["GET /v1/clusters/{identifier}"])
	require.Equal(t, "deleteCluster", tenant["DELETE /v1/clusters/{identifier}"])
	require.Equal(t, "listControlPlaneClasses", tenant["GET /v1/control-plane-classes"])
	require.Equal(t, "getNodeProfile", tenant["GET /v1/node-profiles/{identifier}"])
	require.NotContains(t, tenant, "POST /v1/control-plane-classes")

	operator, err := surfaceActions(Operator().Registrations)
	require.NoError(t, err)
	require.Equal(t, "listClusterReleases", operator["GET /v1/cluster-releases"])
	require.Equal(t, "createMachineImage", operator["POST /v1/machine-images"])
	require.Equal(t, "getMachineImage", operator["GET /v1/machine-images/{identifier}"])
	require.Equal(t, "deleteNodeProfile", operator["DELETE /v1/node-profiles/{identifier}"])
	for _, surface := range []struct {
		registrations []resource.Registration
		actions       map[string]string
	}{
		{Tenant().Registrations, tenant},
		{Operator().Registrations, operator},
	} {
		for _, registration := range surface.registrations {
			for pattern, op := range registration.Patterns {
				require.Equal(t, actionName(registration.AuthzKind, op), surface.actions[pattern], pattern)
			}
		}
	}
}

func TestAuthorizeRoutes(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tenantAuth := admitAuthenticator(t, "nvke.nvidia.com", key.Public(), []string{"viewers", "editors", "unmapped"})
	operatorAuth := admitAuthenticator(t, "operator.nvke.nvidia.com", key.Public(),
		[]string{"catalog-readers", "catalog-admins"})

	tests := []struct {
		name, surface, group, method, path string
		authenticator                      *authn.Authenticator
		audience, tenant                   string
		org                                any
		omitOrg, token                     bool
		want                               int
		wantTenant                         string
		wantOperator                       bool
	}{
		{name: "viewer lists clusters", surface: "tenant", authenticator: tenantAuth, audience: "nvke.nvidia.com",
			group: "viewers", tenant: "org-a", method: http.MethodGet, path: "/v1/clusters", token: true,
			want: http.StatusNoContent, wantTenant: "org-a"},
		{name: "viewer heads clusters", surface: "tenant", authenticator: tenantAuth, audience: "nvke.nvidia.com",
			group: "viewers", tenant: "org-a", method: http.MethodHead, path: "/v1/clusters", token: true,
			want: http.StatusNoContent, wantTenant: "org-a"},
		{name: "unmapped group cannot head a cluster", surface: "tenant", authenticator: tenantAuth,
			audience: "nvke.nvidia.com", group: "unmapped", tenant: "org-a", method: http.MethodHead,
			path: "/v1/clusters/example", token: true,
			want: http.StatusForbidden},
		{name: "viewer cannot create", surface: "tenant", authenticator: tenantAuth, audience: "nvke.nvidia.com",
			group: "viewers", tenant: "org-a", method: http.MethodPost, path: "/v1/clusters", token: true,
			want: http.StatusForbidden},
		{name: "editor creates", surface: "tenant", authenticator: tenantAuth, audience: "nvke.nvidia.com",
			group: "editors", tenant: "org-a", method: http.MethodPost, path: "/v1/clusters", token: true,
			want: http.StatusNoContent, wantTenant: "org-a"},
		{name: "unmapped group", surface: "tenant", authenticator: tenantAuth, audience: "nvke.nvidia.com",
			group: "unmapped", tenant: "org-a", method: http.MethodGet, path: "/v1/clusters", token: true,
			want: http.StatusForbidden},
		{name: "missing token", surface: "tenant", authenticator: tenantAuth, method: http.MethodGet, path: "/v1/clusters",
			want: http.StatusUnauthorized},
		{name: "health check skips authorization", surface: "tenant", authenticator: tenantAuth, method: http.MethodGet,
			path: "/healthz", want: http.StatusOK},
		{name: "head health check skips authorization", surface: "tenant", authenticator: tenantAuth, method: http.MethodHead,
			path: "/healthz", want: http.StatusOK},
		{name: "tenant documentation skips authorization", surface: "tenant", authenticator: tenantAuth,
			method: http.MethodGet, path: "/openapi.yaml", want: http.StatusOK},
		{name: "head tenant documentation skips authorization", surface: "tenant", authenticator: tenantAuth,
			method: http.MethodHead, path: "/openapi.yaml", want: http.StatusOK},
		{name: "operator documentation skips authorization", surface: "operator", authenticator: operatorAuth,
			method: http.MethodGet, path: "/openapi.yaml", want: http.StatusOK},
		{name: "head operator documentation skips authorization", surface: "operator", authenticator: operatorAuth,
			method: http.MethodHead, path: "/openapi.yaml", want: http.StatusOK},
		{name: "unmounted method is not refused", surface: "tenant", authenticator: tenantAuth, audience: "nvke.nvidia.com",
			group: "viewers", tenant: "org-a", method: http.MethodPost, path: "/v1/control-plane-classes", token: true,
			want: http.StatusMethodNotAllowed},
		{name: "viewer cannot delete an encoded slash", surface: "tenant", authenticator: tenantAuth,
			audience: "nvke.nvidia.com", group: "viewers", tenant: "org-a", method: http.MethodDelete,
			path: "/v1/clusters/a%2Fb", token: true,
			want: http.StatusForbidden},
		{name: "viewer cannot delete an encoded dot segment", surface: "tenant", authenticator: tenantAuth,
			audience: "nvke.nvidia.com", group: "viewers", tenant: "org-a", method: http.MethodDelete,
			path: "/v1/clusters/%2e%2e", token: true,
			want: http.StatusForbidden},
		{name: "editor deletes an encoded slash", surface: "tenant", authenticator: tenantAuth, audience: "nvke.nvidia.com",
			group: "editors", tenant: "org-a", method: http.MethodDelete, path: "/v1/clusters/a%2Fb", token: true,
			want: http.StatusNoContent, wantTenant: "org-a"},
		{name: "editor delete with an encoded quote is authorized", surface: "tenant", authenticator: tenantAuth,
			audience: "nvke.nvidia.com", group: "editors", tenant: "org-a", method: http.MethodDelete,
			path: "/v1/clusters/a%22b", token: true,
			want: http.StatusNoContent, wantTenant: "org-a"},
		{name: "trailing slash is not an item", surface: "tenant", authenticator: tenantAuth, audience: "nvke.nvidia.com",
			group: "viewers", tenant: "org-a", method: http.MethodDelete, path: "/v1/clusters/foo/", token: true,
			want: http.StatusNotFound},
		{name: "registered route without an action is refused", surface: "tenant", authenticator: tenantAuth,
			audience: "nvke.nvidia.com", group: "viewers", tenant: "org-a", method: http.MethodGet, path: "/v1/extra",
			token: true, want: http.StatusForbidden},
		{name: "catalog reader lists releases", surface: "operator", authenticator: operatorAuth,
			audience: "operator.nvke.nvidia.com", group: "catalog-readers", tenant: "operator-org",
			method: http.MethodGet, path: "/v1/cluster-releases", token: true,
			want: http.StatusNoContent, wantTenant: "operator-org", wantOperator: true},
		{name: "catalog reader cannot create", surface: "operator", authenticator: operatorAuth,
			audience: "operator.nvke.nvidia.com", group: "catalog-readers", tenant: "operator-org",
			method: http.MethodPost, path: "/v1/cluster-releases", token: true, want: http.StatusForbidden},
		{name: "catalog admin creates", surface: "operator", authenticator: operatorAuth,
			audience: "operator.nvke.nvidia.com", group: "catalog-admins", tenant: "operator-org",
			method: http.MethodPost, path: "/v1/cluster-releases", token: true,
			want: http.StatusNoContent, wantTenant: "operator-org", wantOperator: true},
		{name: "other org cannot create a release", surface: "operator", authenticator: operatorAuth,
			audience: "operator.nvke.nvidia.com", group: "catalog-admins", tenant: "org-x",
			method: http.MethodPost, path: "/v1/cluster-releases", token: true, want: http.StatusForbidden},
		{name: "other org cannot delete a machine image", surface: "operator", authenticator: operatorAuth,
			audience: "operator.nvke.nvidia.com", group: "catalog-admins", tenant: "org-x",
			method: http.MethodDelete, path: "/v1/machine-images/img", token: true, want: http.StatusForbidden},
		{name: "other org cannot list releases", surface: "operator", authenticator: operatorAuth,
			audience: "operator.nvke.nvidia.com", group: "catalog-readers", tenant: "org-x",
			method: http.MethodGet, path: "/v1/cluster-releases", token: true, want: http.StatusForbidden},
		{name: "missing organization cannot create a release", surface: "operator", authenticator: operatorAuth,
			audience: "operator.nvke.nvidia.com", group: "catalog-admins", omitOrg: true,
			method: http.MethodPost, path: "/v1/cluster-releases", token: true, want: http.StatusForbidden},
		{name: "malformed organization cannot create a release", surface: "operator", authenticator: operatorAuth,
			audience: "operator.nvke.nvidia.com", group: "catalog-admins", org: []any{"a", "b"},
			method: http.MethodPost, path: "/v1/cluster-releases", token: true, want: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			registrations := Tenant().Registrations
			if tt.surface == operatorSurface {
				registrations = Operator().Registrations
			}
			actions, err := surfaceActions(registrations)
			require.NoError(t, err)
			client, err := newAuthorizer(
				filepath.Join("..", "..", "config", "auth", tt.surface), []string{"issuer"}, actionNames(actions),
			)
			require.NoError(t, err)

			var caller authz.Caller
			var saw bool
			mux := http.NewServeMux()
			mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			mountDocumentation(mux, Surface{Name: tt.surface, Registrations: registrations}, resource.SnakeCase, true)
			record := func(w http.ResponseWriter, r *http.Request) {
				caller, saw = authz.CallerFromContext(r.Context())
				w.WriteHeader(http.StatusNoContent)
			}
			for pattern := range actions {
				mux.HandleFunc(pattern, record)
			}
			// A route mounted beside the registrations, with no Cedar action.
			mux.HandleFunc("GET /v1/extra", record)
			server := httptest.NewServer(tt.authenticator.Wrap(authorize(client, mux, actions, tt.surface, mux)))
			t.Cleanup(server.Close)

			request, err := http.NewRequest(tt.method, server.URL+tt.path, nil)
			require.NoError(t, err)
			if tt.token {
				organization := any(tt.tenant)
				if tt.omitOrg {
					organization = nil
				} else if tt.org != nil {
					organization = tt.org
				}
				request.Header.Set("Authorization", "Bearer "+mintGroupToken(t, key, tt.audience, tt.group, organization))
			}
			response, err := server.Client().Do(request)
			require.NoError(t, err)
			require.Equal(t, tt.want, response.StatusCode)
			require.NoError(t, response.Body.Close())
			if tt.wantTenant == "" {
				require.False(t, saw)
				return
			}
			require.True(t, saw)
			require.Equal(t, tt.wantTenant, caller.Tenant)
			require.Equal(t, tt.wantOperator, caller.Operator)
		})
	}
}

func TestAuthzDirRequiresAuthConfig(t *testing.T) {
	commandLine, args := flag.CommandLine, os.Args
	t.Cleanup(func() { flag.CommandLine, os.Args = commandLine, args })
	flag.CommandLine = flag.NewFlagSet("public-api", flag.ContinueOnError)
	os.Args = []string{"public-api", "--authz-dir", "bundle"}
	err := Run("test", Tenant(), resource.ClientConfig{})
	require.ErrorContains(t, err, "--authz-dir requires --auth-config")
}

func admitAuthenticator(t *testing.T, audience string, key crypto.PublicKey, groups []string) *authn.Authenticator {
	t.Helper()
	verifier, err := authn.NewVerifier(&authn.Config{
		Audiences: []string{audience},
		Issuers: []authn.Issuer{{
			Name: "issuer", Issuer: "https://issuer.example.com",
			JWKS: &authn.JWKSKeys{URI: "https://issuer.example.com/keys"}, Algorithms: []string{"ES256"},
			Admit: &authn.Admit{Groups: groups},
		}},
	}, map[string]authn.KeySource{"issuer": staticKey{key}})
	require.NoError(t, err)
	authenticator, err := authn.NewAuthenticator(verifier, authn.ModeEnforcing, slog.Default(), nil)
	require.NoError(t, err)
	return authenticator
}

func mintGroupToken(t *testing.T, key *ecdsa.PrivateKey, audience, group string, organization any) string {
	t.Helper()
	claims := jwt.MapClaims{
		"iss": "https://issuer.example.com", "aud": []string{audience}, "sub": "alice",
		"exp": time.Now().Add(time.Hour).Unix(), "groups": []string{group},
	}
	if organization != nil {
		claims["organization"] = organization
	}
	token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	signed, err := token.SignedString(key)
	require.NoError(t, err)
	return signed
}
