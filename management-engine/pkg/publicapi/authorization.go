// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// This file connects public operations to shared authorization and trusted tenant routing.
package publicapi

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/dsx-ai-factory/nvke/auth/authn"
	"github.com/dsx-ai-factory/nvke/auth/authz"
	"github.com/dsx-ai-factory/nvke/auth/authz/localbundle"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

const (
	tenantSurface   = "tenant"
	operatorSurface = "operator"
)

// authorization holds one startup-loaded policy bundle for an API surface.
type authorization struct {
	bundle  *localbundle.LocalBundle
	client  *authz.Client
	surface string
	naming  resource.Naming
}

// configureAuthorization enables authentication and authorization together.
func configureAuthorization(
	ctx context.Context,
	bundleDir string,
	cfg *resource.ClientConfig,
	registrations []resource.Registration,
) (*authn.Authenticator, error) {
	if bundleDir == "" {
		return nil, fmt.Errorf("--auth-dir is required")
	}
	bundleDir, err := localbundle.ResolveDirectory(bundleDir)
	if err != nil {
		return nil, err
	}
	authPath := filepath.Join(bundleDir, "authentication.yaml")
	authenticator, err := authn.Setup(ctx, authn.Options{ConfigPath: authPath}, slog.Default())
	if err != nil {
		return nil, err
	}
	authorizer, err := newAuthorization(cfg.Surface, bundleDir, authenticator.IssuerNames(), registrations)
	if err != nil {
		return nil, fmt.Errorf("configure %s authorization: %w", cfg.Surface, err)
	}
	authorizer.naming = cfg.Naming
	cfg.WrapOperation = authorizer.wrap
	if cfg.Surface == tenantSurface {
		cfg.Namespace = tenantNamespace
	}
	return authenticator, nil
}

// newAuthorization loads policies for exactly the operations mounted on this surface.
func newAuthorization(
	surface string,
	dir string,
	issuers []string,
	registrations []resource.Registration,
) (*authorization, error) {
	if surface != tenantSurface && surface != operatorSurface {
		return nil, fmt.Errorf("unsupported API surface %q", surface)
	}
	actions := []string{}
	types := []string{"Collection"}
	for _, registration := range registrations {
		kind := resourceKind(registration.Info)
		if kind == "" {
			return nil, fmt.Errorf("registered resource has no kind")
		}
		types = append(types, kind)
		for _, op := range registration.Info.Verbs {
			actions = append(actions, operationAction(registration.Info, op))
		}
	}
	slices.Sort(types)
	bundle, err := localbundle.New(localbundle.Options{
		Dir: dir, Issuers: issuers, Actions: actions, ResourceTypes: slices.Compact(types),
	})
	if err != nil {
		return nil, err
	}
	client, err := authz.NewClient(bundle, authn.ModeEnforcing, slog.Default(), nil)
	if err != nil {
		return nil, err
	}
	return &authorization{bundle: bundle, client: client, surface: surface}, nil
}

// resourceKind uses the public cluster name in policy actions and resource types.
func resourceKind(info resource.ResourceInfo) string {
	if info.GVK.Kind == "NVKECluster" {
		return "Cluster"
	}
	return info.GVK.Kind
}

// operationAction gives each registered operation its stable policy action.
func operationAction(info resource.ResourceInfo, op resource.Operation) string {
	kind := resourceKind(info)
	if op == resource.OpList {
		if strings.HasSuffix(kind, "Class") {
			kind += "es"
		} else {
			kind += "s"
		}
	}
	return string(op) + kind
}

// wrap refuses requests before body parsing or datastore access.
func (a *authorization) wrap(info resource.ResourceInfo, op resource.Operation, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, err := a.authorize(r.Context(), info, op, r.PathValue("identifier"))
		if err != nil {
			resource.WriteError(w, err, a.naming)
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// authorize gates the API surface and checks policy against the caller's own namespace.
func (a *authorization) authorize(
	ctx context.Context,
	info resource.ResourceInfo,
	op resource.Operation,
	identifier string,
) (context.Context, error) {
	principal, ok := authn.PrincipalFromContext(ctx)
	if !ok {
		return ctx, resource.Unauthorized()
	}
	caller, err := a.bundle.ResolveCaller(*principal)
	if err != nil {
		return ctx, authorizationError(ctx, err)
	}
	if len(validation.IsDNS1123Label(caller.Tenant)) != 0 || caller.Operator != (a.surface == operatorSurface) {
		return ctx, resource.Forbidden()
	}
	if a.surface == tenantSurface {
		if _, err := namespaceForTenant(caller.Tenant); err != nil {
			return ctx, err
		}
	}
	target := authz.Resource{Type: resourceKind(info), ID: identifier, Scope: authz.ScopeGlobal}
	if op == resource.OpCreate || op == resource.OpList {
		target.Type, target.ID = "Collection", info.Resource
	} else if len(validation.IsDNS1123Subdomain(identifier)) != 0 {
		return ctx, resource.Invalid()
	}
	if info.Scope == resource.Namespaced {
		switch op {
		case resource.OpCreate:
			target.Scope, target.Tenant = authz.ScopeCreate, caller.Tenant
		case resource.OpList:
			target.Scope = authz.ScopeList
		default:
			target.Scope, target.Tenant = authz.ScopeObject, caller.Tenant
		}
	}
	authorized, err := a.client.Check(ctx, authz.Target{Action: operationAction(info, op), Resource: target})
	if err != nil {
		return ctx, authorizationError(ctx, err)
	}
	return authorized, nil
}

// authorizationError preserves public problem responses without exposing policy details.
func authorizationError(ctx context.Context, err error) error {
	switch err {
	case authz.ErrDenied, authz.ErrNoTenant:
		return resource.Forbidden()
	case authz.ErrNotFound:
		return &resource.Error{Status: http.StatusNotFound, Code: "notFound", Title: "The resource was not found."}
	default:
		slog.ErrorContext(ctx, "authorization unavailable", "error", err)
		return &resource.Error{
			Status: http.StatusServiceUnavailable, Code: "authorizationUnavailable", Title: "Authorization is unavailable.",
		}
	}
}

// tenantNamespace scopes datastore operations to the caller authorized by this API.
func tenantNamespace(ctx context.Context) (string, error) {
	caller, ok := authz.CallerFromContext(ctx)
	if !ok || caller.Operator {
		return "", resource.Forbidden()
	}
	return namespaceForTenant(caller.Tenant)
}

// namespaceForTenant maps a DNS-label tenant ID to tenant-<ID> within Kubernetes' name limit.
// Reserved tenant IDs are refused even though the namespace has a prefix.
func namespaceForTenant(tenant string) (string, error) {
	namespace := "tenant-" + tenant
	if len(validation.IsDNS1123Label(tenant)) != 0 || len(namespace) > validation.DNS1123LabelMaxLength ||
		tenant == "default" || strings.HasPrefix(tenant, "kube-") ||
		strings.HasPrefix(tenant, "nvke-") || strings.HasPrefix(tenant, "management-") {
		return "", resource.Forbidden()
	}
	return namespace, nil
}
