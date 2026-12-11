// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package localbundle_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/auth/authn"
	"github.com/dsx-ai-factory/nvke/auth/authz"
)

func TestTenantExpression(t *testing.T) {
	t.Parallel()

	many := make([]any, 2048)
	for i := range many {
		many[i] = "x"
	}
	for _, tt := range []struct {
		name           string
		expression     string
		claims         map[string]any
		resourceTenant string
		operators      bool
		want           authz.Outcome
	}{
		{name: "prefix", expression: `'nca-' + claims.nan`, claims: map[string]any{"nan": "123"}, resourceTenant: "nca-123", want: authz.OutcomeAllow},
		{name: "isolation after mapping", expression: `'nca-' + claims.nan`, claims: map[string]any{"nan": "123"}, resourceTenant: "nca-456", want: authz.OutcomeNotFound},
		{name: "missing claim on global route", expression: `'nca-' + claims.nan`, want: authz.OutcomeNoTenant},
		{name: "wrong claim type", expression: `'nca-' + claims.nan`, claims: map[string]any{"nan": float64(123)}, want: authz.OutcomeNoTenant},
		{name: "dynamic non-string result", expression: `claims.nan`, claims: map[string]any{"nan": []any{"123"}}, want: authz.OutcomeNoTenant},
		{name: "empty result", expression: `''`, want: authz.OutcomeNoTenant},
		{name: "invalid result", expression: `claims.nan`, claims: map[string]any{"nan": " padded "}, want: authz.OutcomeNoTenant},
		{name: "aud is unavailable", expression: `claims.aud[0]`, claims: map[string]any{"aud": []any{"chosen-tenant"}}, want: authz.OutcomeNoTenant},
		{name: "nonce is unavailable", expression: `claims.nonce`, claims: map[string]any{"nonce": "chosen-tenant"}, want: authz.OutcomeNoTenant},
		{name: "cost limit", expression: `claims.values.exists(x, x == 'absent') ? 'a' : 'b'`, claims: map[string]any{"values": many}, want: authz.OutcomeNoTenant},
		{name: "operator tenant from unprivileged issuer", expression: `claims.org`, claims: map[string]any{"org": operatorTenant}, want: authz.OutcomeDeny},
		{name: "operator issuer", expression: `claims.org`, claims: map[string]any{"org": operatorTenant}, operators: true, resourceTenant: "another-tenant", want: authz.OutcomeAllow},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			f := conformanceBundle()
			mapping := fmt.Sprintf("tenant: {expression: %q}", tt.expression)
			if tt.operators {
				mapping += "\n    operators: true"
			}
			f["authorization.yaml"] = strings.Replace(f["authorization.yaml"], "tenant: {claim: organization}", mapping, 1)
			dir := t.TempDir()
			writeBundle(t, dir, f)
			lb, err := newConformanceBundle(dir)
			require.NoError(t, err)

			resource := authz.Resource{Type: "Cluster", ID: "c1", Scope: authz.ScopeGlobal}
			if tt.resourceTenant != "" {
				resource.Scope, resource.Tenant = authz.ScopeObject, tt.resourceTenant
			}
			decision, err := lb.Authorize(t.Context(), authz.Query{
				Principal: authn.Principal{IssuerName: "keycloak", Subject: "alice", Claims: tt.claims},
				Action:    "getCluster", Resource: resource,
			})
			require.NoError(t, err)
			assert.Equal(t, tt.want, decision.Outcome)
			assert.Equal(t, tt.operators, decision.Caller.Operator)
			if tt.want == authz.OutcomeAllow && !tt.operators {
				assert.Equal(t, tt.resourceTenant, decision.Caller.Tenant)
			}
			if value, exists := tt.claims["nonce"]; exists {
				assert.Equal(t, "chosen-tenant", value, "evaluation must not mutate the verified claims")
			}
		})
	}
}
