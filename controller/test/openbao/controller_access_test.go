//go:build openbao_integration

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package openbao

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api/testutil/oidc"
)

// controllerToken logs the controller in to its role in namespace nvke and returns its Vault token.
func controllerToken(t *testing.T, s *server, jwks *oidc.Server) string {
	t.Helper()
	jwt, err := jwks.Sign(oidc.TokenSpec{Audience: []string{"nvke:pki:controller"}, Claims: map[string]any{"sub": controllerSubject}})
	require.NoError(t, err)
	token, resp := s.login(t, "nvke", "nvke-jwt", "nvke-controller", jwt)
	require.Equal(t, http.StatusOK, resp.status, "the controller cannot log in: %s", resp.raw)
	return token
}

// roleBody returns a valid role body for the control-plane agents of cluster, changed by edit.
func roleBody(cluster string, edit func(body map[string]any)) map[string]any {
	body := map[string]any{
		"role_type":               "jwt",
		"user_claim":              "sub",
		"bound_claims_type":       "glob",
		"bound_claims":            map[string]any{"sub": "spiffe://example.test/tenant/t1/service/cp-node-agent/cluster/" + cluster + "/bm/*"},
		"bound_audiences":         "nvke:pki:agent",
		"token_policies":          "nvke-cluster-" + cluster,
		"token_no_default_policy": true,
		"token_ttl":               "5m",
		"token_max_ttl":           "5m",
	}
	if edit != nil {
		edit(body)
	}
	return body
}

func TestControllerLogin(t *testing.T) {
	s := startServer(t)
	jwks, args := startIssuer(t)
	runScript(t, vaultEnv(s), args...)

	tests := []struct {
		name      string
		spec      oidc.TokenSpec
		wantLogin bool
	}{
		{
			name:      "controller subject and audience",
			spec:      oidc.TokenSpec{Audience: []string{"nvke:pki:controller"}, Claims: map[string]any{"sub": controllerSubject}},
			wantLogin: true,
		},
		{
			name: "another service's subject",
			spec: oidc.TokenSpec{Audience: []string{"nvke:pki:controller"}, Claims: map[string]any{"sub": "spiffe://example.test/nvke-service/other"}},
		},
		{
			name: "agent audience",
			spec: oidc.TokenSpec{Audience: []string{"nvke:pki:agent"}, Claims: map[string]any{"sub": controllerSubject}},
		},
		{
			name: "signed with a key the JWKS does not publish",
			spec: oidc.TokenSpec{Audience: []string{"nvke:pki:controller"}, Claims: map[string]any{"sub": controllerSubject}, UntrustedKey: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			jwt, err := jwks.Sign(tt.spec)
			require.NoError(t, err)

			token, resp := s.login(t, "nvke", "nvke-jwt", "nvke-controller", jwt)

			if !tt.wantLogin {
				assert.NotEqual(t, http.StatusOK, resp.status, string(resp.raw))
				assert.Empty(t, token)
				return
			}
			require.Equal(t, http.StatusOK, resp.status, string(resp.raw))
			// The token holds the management policy alone, without the default policy, for five minutes.
			var login struct {
				Auth struct {
					Policies      []string `json:"policies"`
					LeaseDuration int      `json:"lease_duration"`
				} `json:"auth"`
			}
			require.NoError(t, json.Unmarshal(resp.raw, &login))
			assert.Equal(t, []string{"nvke-controller-manage"}, login.Auth.Policies)
			assert.Equal(t, 300, login.Auth.LeaseDuration)
		})
	}
}

func TestControllerManagePermissions(t *testing.T) {
	s := startServer(t)
	jwks, args := startIssuer(t)
	runScript(t, vaultEnv(s), args...)
	token := controllerToken(t, s, jwks)

	const cluster = "11111111-2222-3333-4444-555555555555"
	clusterPolicy := "sys/policies/acl/nvke-cluster-" + cluster
	clusterRole := "auth/nvke-jwt/role/nvke-cluster-" + cluster
	agentPolicy := map[string]any{"policy": `path "nvke-pki/issuer/example/sign-intermediate" {
  capabilities = ["update"]
}
`}

	// The rows run in order: once this cluster's role exists, each denied write to it is an update that only a
	// constraint of the policy refuses.
	tests := []struct {
		name       string
		method     string
		path       string
		body       any
		wantStatus int
		why        string
	}{
		{
			name: "write this cluster's policy", method: http.MethodPut, path: clusterPolicy, body: agentPolicy,
			wantStatus: http.StatusNoContent, why: "the controller's job: one ACL policy per cluster",
		},
		{
			name: "write a policy outside the prefix", method: http.MethodPut, path: "sys/policies/acl/ops-admin", body: agentPolicy,
			wantStatus: http.StatusForbidden, why: "the controller writes only nvke-cluster-* policies",
		},
		{
			name: "rewrite the management policy", method: http.MethodPut, path: "sys/policies/acl/nvke-controller-manage", body: agentPolicy,
			wantStatus: http.StatusForbidden, why: "the controller cannot widen its own policy directly",
		},
		{
			name: "write this cluster's role", method: http.MethodPost, path: clusterRole, body: roleBody(cluster, nil),
			wantStatus: http.StatusNoContent, why: "the controller's job: one agent login role per cluster",
		},
		{
			name: "write a role outside the prefix", method: http.MethodPost, path: "auth/nvke-jwt/role/ops-admin", body: roleBody(cluster, nil),
			wantStatus: http.StatusForbidden, why: "the controller writes only nvke-cluster-* roles",
		},
		{
			name: "role that adds a policy after a comma", method: http.MethodPost, path: clusterRole,
			body:       roleBody(cluster, func(b map[string]any) { b["token_policies"] = "nvke-cluster-a,nvke-controller-manage" }),
			wantStatus: http.StatusForbidden, why: "an agent role must not slip the management policy in after a comma",
		},
		{
			name: "role for the controller's audience", method: http.MethodPost, path: clusterRole,
			body:       roleBody(cluster, func(b map[string]any) { b["bound_audiences"] = "nvke:pki:controller" }),
			wantStatus: http.StatusForbidden, why: "agent roles accept only tokens minted for agents",
		},
		{
			name: "mount a secrets engine", method: http.MethodPost, path: "sys/mounts/evil", body: map[string]any{"type": "kv"},
			wantStatus: http.StatusForbidden, why: "the controller manages roles and policies, nothing else",
		},
		{
			name: "delete this cluster's role", method: http.MethodDelete, path: clusterRole,
			wantStatus: http.StatusNoContent, why: "cluster teardown removes its role",
		},
		{
			name: "delete this cluster's policy", method: http.MethodDelete, path: clusterPolicy,
			wantStatus: http.StatusNoContent, why: "cluster teardown removes its policy",
		},
	}
	// The same prefixed path is forbidden outside the NVKE namespace, even
	// when the target namespace exists and the controller knows its name.
	created := s.do(t, s.rootToken, "", http.MethodPost, "sys/namespaces/other", map[string]any{})
	require.Equal(t, http.StatusOK, created.status)
	for _, namespace := range []string{"", "other"} {
		t.Run("policy outside NVKE namespace "+namespace, func(t *testing.T) {
			resp := s.do(t, token, namespace, http.MethodPut, clusterPolicy, agentPolicy)
			require.Equal(t, http.StatusForbidden, resp.status)
		})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := s.do(t, token, "nvke", tt.method, tt.path, tt.body)

			require.Equal(t, tt.wantStatus, resp.status, "%s\n%s", tt.why, resp.raw)
			if tt.wantStatus == http.StatusForbidden {
				// Denied by the ACL, not refused by the backend for some other reason.
				assert.Contains(t, strings.Join(resp.errors, "\n"), "permission denied")
			}
		})
	}
}
