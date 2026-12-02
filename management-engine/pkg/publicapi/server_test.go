// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// These tests check startup options and tenant namespace mapping.

package publicapi

import (
	"flag"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/auth/authz"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

// TestTenantNamespace accepts only an authorized caller with a safe tenant namespace.
func TestTenantNamespace(t *testing.T) {
	for _, tc := range []struct {
		name   string
		caller *authz.Caller
		want   string
	}{
		{name: "missing caller"},
		{name: "tenant", caller: &authz.Caller{Tenant: "org-a"}, want: "tenant-org-a"},
		{name: "prefixed tenant ID", caller: &authz.Caller{Tenant: "tenant-a"}, want: "tenant-tenant-a"},
		{name: "maximum tenant ID", caller: &authz.Caller{Tenant: strings.Repeat("a", 56)},
			want: "tenant-" + strings.Repeat("a", 56)},
		{name: "namespace too long", caller: &authz.Caller{Tenant: strings.Repeat("a", 57)}},
		{name: "tenant ID starts with hyphen", caller: &authz.Caller{Tenant: "-a"}},
		{name: "operator", caller: &authz.Caller{Tenant: "operator-org", Operator: true}},
		{name: "missing tenant", caller: &authz.Caller{}},
		{name: "invalid namespace", caller: &authz.Caller{Tenant: "ORG_A"}},
		{name: "default namespace", caller: &authz.Caller{Tenant: "default"}},
		{name: "kubernetes namespace", caller: &authz.Caller{Tenant: "kube-system"}},
		{name: "nvke namespace", caller: &authz.Caller{Tenant: "nvke-system"}},
		{name: "service namespace", caller: &authz.Caller{Tenant: "management-engine-system"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			if tc.caller != nil {
				ctx = authz.ContextWithCaller(ctx, *tc.caller)
			}
			actual, err := tenantNamespace(ctx)
			require.Equal(t, tc.want, actual)
			if tc.want == "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestRunFieldNaming validates startup naming choices before initializing authentication.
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
