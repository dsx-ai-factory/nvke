// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vault

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recorded is one request the fake Vault received.
type recorded struct {
	method, path, namespace, token, contentType string
	body                                        map[string]any
}

// recordingVault answers every request with status and records it.
func recordingVault(t *testing.T, status int) (*Client, *[]recorded) {
	t.Helper()
	var got []recorded
	c := fakeVault(t, "nvke", func(w http.ResponseWriter, r *http.Request) {
		rec := recorded{
			method: r.Method, path: r.URL.Path, namespace: r.Header.Get("X-Vault-Namespace"),
			token: r.Header.Get("X-Vault-Token"), contentType: r.Header.Get("Content-Type"),
		}
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		if len(raw) > 0 {
			assert.NoError(t, json.Unmarshal(raw, &rec.body))
		}
		got = append(got, rec)
		w.WriteHeader(status)
	})
	return c, &got
}

func TestWriteJWTRole(t *testing.T) {
	c, got := recordingVault(t, http.StatusNoContent)

	err := c.WriteJWTRole(context.Background(), "s.token", "nvke-jwt", "nvke-cluster-abc", JWTRole{
		SubjectGlob: "spiffe://example.test/cp-node-agent/cluster/abc/bm/*",
		Audience:    "nvke:pki:agent",
		Policy:      "nvke-cluster-abc",
		TokenTTL:    5 * time.Minute,
	})

	require.NoError(t, err)
	require.Len(t, *got, 1)
	req := (*got)[0]
	assert.Equal(t, http.MethodPost, req.method)
	assert.Equal(t, "/v1/auth/nvke-jwt/role/nvke-cluster-abc", req.path)
	assert.Equal(t, "nvke", req.namespace)
	assert.Equal(t, "s.token", req.token)
	assert.Equal(t, "application/json", req.contentType)
	// Exactly the parameters, and the values, that setup-vault-pki.sh's nvke-controller-manage policy requires.
	assert.Equal(t, map[string]any{
		"role_type":               "jwt",
		"user_claim":              "sub",
		"bound_claims_type":       "glob",
		"bound_claims":            map[string]any{"sub": "spiffe://example.test/cp-node-agent/cluster/abc/bm/*"},
		"bound_audiences":         "nvke:pki:agent",
		"token_policies":          "nvke-cluster-abc",
		"token_no_default_policy": true,
		"token_ttl":               "5m",
		"token_max_ttl":           "5m",
	}, req.body)
}

func TestWritePolicy(t *testing.T) {
	c, got := recordingVault(t, http.StatusNoContent)

	err := c.WritePolicy(context.Background(), "s.token", "nvke-cluster-abc", "path \"a\" {\n  capabilities = [\"update\"]\n}\n")

	require.NoError(t, err)
	require.Len(t, *got, 1)
	req := (*got)[0]
	assert.Equal(t, http.MethodPut, req.method)
	assert.Equal(t, "/v1/sys/policies/acl/nvke-cluster-abc", req.path)
	assert.Equal(t, "nvke", req.namespace)
	assert.Equal(t, "s.token", req.token)
	assert.Equal(t, map[string]any{"policy": "path \"a\" {\n  capabilities = [\"update\"]\n}\n"}, req.body)
}

func TestDeletes(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		wantErr  string
		retrying bool
	}{
		{name: "deleted", status: http.StatusNoContent},
		{name: "already gone", status: http.StatusNotFound},
		{name: "denied", status: http.StatusForbidden, wantErr: "http 403"},
		{name: "unavailable", status: http.StatusServiceUnavailable, wantErr: "http 503", retrying: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, got := recordingVault(t, tt.status)

			roleErr := c.DeleteJWTRole(context.Background(), "s.token", "nvke-jwt", "nvke-cluster-abc")
			policyErr := c.DeletePolicy(context.Background(), "s.token", "nvke-cluster-abc")

			require.Len(t, *got, 2)
			assert.Equal(t, recorded{method: http.MethodDelete, path: "/v1/auth/nvke-jwt/role/nvke-cluster-abc", namespace: "nvke", token: "s.token"}, (*got)[0])
			assert.Equal(t, recorded{method: http.MethodDelete, path: "/v1/sys/policies/acl/nvke-cluster-abc", namespace: "nvke", token: "s.token"}, (*got)[1])
			for _, err := range []error{roleErr, policyErr} {
				if tt.wantErr == "" {
					assert.NoError(t, err)
					continue
				}
				require.ErrorContains(t, err, tt.wantErr)
				var vaultErr *Error
				require.ErrorAs(t, err, &vaultErr)
				assert.Equal(t, tt.retrying, vaultErr.Retryable())
			}
		})
	}
}

func TestManageRefuses(t *testing.T) {
	c := fakeVault(t, "", func(http.ResponseWriter, *http.Request) {
		t.Error("a refused request reached Vault")
	})
	role := JWTRole{SubjectGlob: "spiffe://x/*", Audience: "aud", Policy: "p", TokenTTL: 5 * time.Minute}
	ctx := context.Background()

	tests := []struct {
		name    string
		call    func() error
		wantErr string
	}{
		{name: "role on a dot-segment mount", call: func() error { return c.WriteJWTRole(ctx, "t", "../sys", "r", role) }, wantErr: "invalid vault"},
		{name: "role with a bad name", call: func() error { return c.WriteJWTRole(ctx, "t", "m", "a b", role) }, wantErr: "invalid vault"},
		{name: "role with a bad policy", call: func() error {
			bad := role
			bad.Policy = "a,b"
			return c.WriteJWTRole(ctx, "t", "m", "r", bad)
		}, wantErr: "invalid vault"},
		{name: "role without a token", call: func() error { return c.WriteJWTRole(ctx, "", "m", "r", role) }, wantErr: "token is empty"},
		{name: "role without a subject", call: func() error {
			bad := role
			bad.SubjectGlob = ""
			return c.WriteJWTRole(ctx, "t", "m", "r", bad)
		}, wantErr: "subject glob"},
		{name: "role with a sub-second TTL", call: func() error {
			bad := role
			bad.TokenTTL = time.Millisecond
			return c.WriteJWTRole(ctx, "t", "m", "r", bad)
		}, wantErr: "under a second"},
		{name: "policy with a bad name", call: func() error { return c.WritePolicy(ctx, "t", "a/../b", "x") }, wantErr: "invalid vault"},
		{name: "empty policy", call: func() error { return c.WritePolicy(ctx, "t", "p", "") }, wantErr: "policy text is empty"},
		{name: "policy without a token", call: func() error { return c.WritePolicy(ctx, "", "p", "x") }, wantErr: "token is empty"},
		{name: "delete role without a token", call: func() error { return c.DeleteJWTRole(ctx, "", "m", "r") }, wantErr: "token is empty"},
		{name: "delete a badly named policy", call: func() error { return c.DeletePolicy(ctx, "t", "") }, wantErr: "invalid vault"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.ErrorContains(t, tt.call(), tt.wantErr)
		})
	}
}

func TestVaultDuration(t *testing.T) {
	tests := []struct {
		in   time.Duration
		want string
	}{
		{in: 5 * time.Minute, want: "5m"},
		{in: 2 * time.Hour, want: "2h"},
		{in: 90 * time.Second, want: "90s"},
	}
	for _, tt := range tests {
		t.Run(tt.want, func(t *testing.T) {
			assert.Equal(t, tt.want, vaultDuration(tt.in))
		})
	}
}
