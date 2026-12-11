// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// These tests verify public API startup options and authentication boundaries.

package publicapi

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/auth/authn"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

func TestRunFieldNaming(t *testing.T) {
	for _, tc := range []struct {
		name      string
		args      []string
		wantError bool
	}{
		{name: "default"},
		{name: "snake", args: []string{"--field-naming=snake_case"}},
		{name: "camel", args: []string{"--field-naming=camelCase"}},
		{name: "empty", args: []string{"--field-naming="}, wantError: true},
		{name: "unknown", args: []string{"--field-naming=kebab-case"}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commandLine, args := flag.CommandLine, os.Args
			t.Cleanup(func() { flag.CommandLine, os.Args = commandLine, args })
			flag.CommandLine = flag.NewFlagSet("public-api", flag.ContinueOnError)
			os.Args = append([]string{"public-api", "--version"}, tc.args...)
			err := Run("test", Tenant(), resource.ClientConfig{})
			if tc.wantError {
				require.ErrorContains(t, err, "invalid --field-naming")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestServerRoutes(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tenant := newAuthenticator(t, "nvke.nvidia.com", key.Public())
	operator := newAuthenticator(t, "operator.nvke.nvidia.com", key.Public())
	tenantToken := mintToken(t, key, "nvke.nvidia.com")
	operatorToken := mintToken(t, key, "operator.nvke.nvidia.com")

	tests := []struct {
		name          string
		authenticator *authn.Authenticator
		path          string
		token         string
		want          int
		wantPrincipal bool
		naming        resource.Naming
	}{
		{name: "disabled serves the route", path: "/v1/clusters", want: http.StatusNoContent},
		{name: "health check skips authentication", authenticator: tenant, path: "/healthz", want: http.StatusOK},
		{name: "documentation without authentication", path: "/openapi.yaml", want: http.StatusOK},
		{name: "documentation remains anonymous", authenticator: tenant, path: "/openapi.yaml", want: http.StatusOK},
		{
			name: "camelCase documentation", authenticator: tenant, path: "/openapi.yaml",
			naming: resource.CamelCase, want: http.StatusOK,
		},
		{
			name: "unavailable documentation", authenticator: tenant, path: "/openapi.yaml",
			naming: resource.Naming(255), want: http.StatusServiceUnavailable,
		},
		{
			name: "unavailable documentation preserves health", authenticator: tenant, path: "/healthz",
			naming: resource.Naming(255), want: http.StatusOK,
		},
		{
			name: "unavailable documentation preserves authentication", authenticator: tenant, path: "/v1/clusters",
			naming: resource.Naming(255), want: http.StatusUnauthorized,
		},
		{
			name: "unavailable documentation preserves resource access", authenticator: tenant, path: "/v1/clusters",
			naming: resource.Naming(255), token: tenantToken, want: http.StatusNoContent, wantPrincipal: true,
		},
		{name: "missing token", authenticator: tenant, path: "/v1/clusters", want: http.StatusUnauthorized},
		{
			name: "matching audience", authenticator: tenant, path: "/v1/clusters",
			token: tenantToken, want: http.StatusNoContent, wantPrincipal: true,
		},
		{
			name: "other audience", authenticator: tenant, path: "/v1/clusters",
			token: operatorToken, want: http.StatusUnauthorized,
		},
		{
			name: "operator config accepts its own audience", authenticator: operator, path: "/v1/clusters",
			token: operatorToken, want: http.StatusNoContent, wantPrincipal: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var sawPrincipal bool
			mux := http.NewServeMux()
			mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			mux.HandleFunc("GET /v1/clusters", func(w http.ResponseWriter, r *http.Request) {
				_, sawPrincipal = authn.PrincipalFromContext(r.Context())
				w.WriteHeader(http.StatusNoContent)
			})
			mountDocumentation(mux, Tenant(), tt.naming, tt.authenticator != nil)
			handler := http.Handler(mux)
			if tt.authenticator != nil {
				handler = tt.authenticator.Wrap(handler)
			}
			server := httptest.NewServer(handler)
			t.Cleanup(server.Close)

			request, err := http.NewRequest(http.MethodGet, server.URL+tt.path, nil)
			require.NoError(t, err)
			if tt.token != "" {
				request.Header.Set("Authorization", "Bearer "+tt.token)
			}
			response, err := server.Client().Do(request)
			require.NoError(t, err)
			require.Equal(t, tt.want, response.StatusCode)
			require.Equal(t, tt.wantPrincipal, sawPrincipal)
			if tt.path == "/openapi.yaml" && tt.want == http.StatusOK {
				data, err := io.ReadAll(response.Body)
				require.NoError(t, err)
				document, err := openapi3.NewLoader().LoadFromData(data)
				require.NoError(t, err)
				var security openapi3.SecurityRequirements
				if tt.authenticator != nil {
					security = openapi3.SecurityRequirements{{"bearerAuth": {}}}
				}
				require.Equal(t, security, document.Security)
				for _, path := range []string{livenessPath, readinessPath} {
					require.NotNil(t, document.Paths.Value(path).Get.Security)
					require.Empty(t, *document.Paths.Value(path).Get.Security)
				}
			}
			require.NoError(t, response.Body.Close())
		})
	}
}

type staticKey struct{ key crypto.PublicKey }

func (s staticKey) KeyFor(context.Context, string) (crypto.PublicKey, error) { return s.key, nil }

func newAuthenticator(t *testing.T, audience string, key crypto.PublicKey) *authn.Authenticator {
	t.Helper()
	verifier, err := authn.NewVerifier(&authn.Config{
		Audiences: []string{audience},
		Issuers: []authn.Issuer{{
			Name:       "issuer",
			Issuer:     "https://issuer.example.com",
			JWKS:       &authn.JWKSKeys{URI: "https://issuer.example.com/keys"},
			Algorithms: []string{"ES256"},
			Admit:      &authn.Admit{Groups: []string{"viewers"}},
		}},
	}, map[string]authn.KeySource{"issuer": staticKey{key}})
	require.NoError(t, err)
	authenticator, err := authn.NewAuthenticator(verifier, authn.ModeEnforcing, slog.Default(), nil)
	require.NoError(t, err)
	return authenticator
}

func mintToken(t *testing.T, key *ecdsa.PrivateKey, audience string) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"iss":    "https://issuer.example.com",
		"aud":    []string{audience},
		"sub":    "alice",
		"exp":    time.Now().Add(time.Hour).Unix(),
		"groups": []string{"viewers"},
	})
	signed, err := token.SignedString(key)
	require.NoError(t, err)
	return signed
}
