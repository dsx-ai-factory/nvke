// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package publicapi

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"

	"github.com/dsx-ai-factory/nvke/auth/authz"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

func TestTenantNamespace(t *testing.T) {
	tests := []struct {
		name       string
		caller     *authz.Caller
		want       string
		wantStatus int
	}{
		{name: "caller tenant", caller: &authz.Caller{Tenant: "org-a"}, want: "tenant-org-a"},
		{name: "authorization off uses the fixed namespace", want: defaultTenantNamespace},
		{name: "empty tenant", caller: &authz.Caller{}, wantStatus: http.StatusForbidden},
		{name: "not a dns label", caller: &authz.Caller{Tenant: "Org_A"}, wantStatus: http.StatusForbidden},
		{name: "longest tenant id", caller: &authz.Caller{Tenant: strings.Repeat("a", maxTenantIDLen)},
			want: tenantNamespacePrefix + strings.Repeat("a", maxTenantIDLen)},
		{name: "prefixed name too long", caller: &authz.Caller{Tenant: strings.Repeat("a", maxTenantIDLen+1)},
			wantStatus: http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.caller != nil {
				ctx = authz.ContextWithCaller(ctx, *tt.caller)
			}
			got, err := tenantNamespace(ctx)
			if tt.wantStatus == 0 {
				require.NoError(t, err)
				require.Equal(t, tt.want, got)
				return
			}
			var public *resource.Error
			require.ErrorAs(t, err, &public)
			require.Equal(t, tt.wantStatus, public.Status)
		})
	}
}

func TestApplyTenantNamespaceUsesCaller(t *testing.T) {
	cfg := resource.ClientConfig{Datastore: &rest.Config{Host: "https://example.invalid"}}
	require.NoError(t, applyTenantNamespace(&cfg))
	ctx := authz.ContextWithCaller(context.Background(), authz.Caller{Tenant: "org-a"})
	got, err := cfg.Namespace(ctx)
	require.NoError(t, err)
	require.Equal(t, "tenant-org-a", got)
	// --authz-dir empty leaves the context without a caller.
	got, err = cfg.Namespace(context.Background())
	require.NoError(t, err)
	require.Equal(t, defaultTenantNamespace, got)
	require.NotNil(t, cfg.CreateNamespace)
}
