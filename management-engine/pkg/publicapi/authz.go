// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package publicapi

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/dsx-ai-factory/nvke/auth/authn"
	"github.com/dsx-ai-factory/nvke/auth/authz"
	"github.com/dsx-ai-factory/nvke/auth/authz/localbundle"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

// resourceType is the type of every resource Check asks about. Policies do not
// name a resource type; the action is what they permit.
const resourceType = "API"

// surfaceActions maps each pattern the registrations mount to its Cedar action.
// A pattern claimed twice is a registration bug.
func surfaceActions(registrations []resource.Registration) (map[string]string, error) {
	actions := make(map[string]string)
	for _, registration := range registrations {
		for pattern, op := range registration.Patterns {
			action := actionName(registration.AuthzKind, op)
			if previous, ok := actions[pattern]; ok && previous != action {
				return nil, fmt.Errorf("pattern %s is claimed by %s and %s", pattern, previous, action)
			}
			actions[pattern] = action
		}
	}
	return actions, nil
}

// actionNames returns each distinct Cedar action in the pattern map.
func actionNames(actions map[string]string) []string {
	seen := make(map[string]struct{}, len(actions))
	var out []string
	for _, action := range actions {
		if _, ok := seen[action]; ok {
			continue
		}
		seen[action] = struct{}{}
		out = append(out, action)
	}
	return out
}

// actionName joins one operation to its authz kind.
func actionName(authzKind string, op resource.Operation) string {
	if op == resource.OpList {
		return "list" + plural(authzKind)
	}
	return string(op) + authzKind
}

// plural is the collection name used in list actions. Class becomes Classes.
func plural(authzKind string) string {
	switch {
	case strings.HasSuffix(authzKind, "s"), strings.HasSuffix(authzKind, "x"), strings.HasSuffix(authzKind, "z"),
		strings.HasSuffix(authzKind, "ch"), strings.HasSuffix(authzKind, "sh"):
		return authzKind + "es"
	default:
		return authzKind + "s"
	}
}

// openPattern reports a request the mux will not dispatch to a resource handler.
// ServeMux matches HEAD with the GET pattern and matches encoded segments as one
// wildcard, so those requests resolve to a pattern in the action map instead.
func openPattern(pattern string) bool {
	switch pattern {
	case "", "GET /healthz", "GET /readyz":
		return true
	}
	// Method-less patterns are the 405 fallbacks Register installs.
	return !strings.Contains(pattern, " ")
}

// newAuthorizer loads the bundle in dir. issuers are the authentication config's
// issuer names. actions are the Cedar actions this surface asks about.
func newAuthorizer(dir string, issuers, actions []string) (*authz.Client, error) {
	bundle, err := localbundle.New(localbundle.Options{
		Dir: dir, Issuers: issuers, Actions: actions, ResourceTypes: []string{resourceType},
	})
	if err != nil {
		return nil, fmt.Errorf("load the authorization bundle in %s: %w", dir, err)
	}
	client, err := authz.NewClient(bundle, authn.ModeEnforcing, slog.Default(), nil)
	if err != nil {
		return nil, fmt.Errorf("build the authorization client: %w", err)
	}
	return client, nil
}

// authorize asks client whether the caller may perform the route ServeMux selected.
// A pattern the registrations did not declare is refused. Probes, unmatched
// paths, and method-less 405 fallbacks are answered by the mux. The operator
// surface sets RequireOperator, so isolation refuses anyone the bundle did not
// mark as the operator tenant before policy runs.
func authorize(
	client *authz.Client, mux *http.ServeMux, actions map[string]string, surface string, next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		action, ok := actions[pattern]
		if !ok {
			if openPattern(pattern) {
				next.ServeHTTP(w, r)
				return
			}
			authz.WriteError(w, r, authz.ErrDenied, slog.Default())
			return
		}
		// The matched pattern is the resource ID. Policies do not read it, and the
		// request path can hold characters Query.Validate refuses.
		resource := authz.Resource{Type: resourceType, ID: pattern, Scope: authz.ScopeGlobal}
		if surface == operatorSurface {
			resource.RequireOperator = true
		}
		ctx, err := client.Check(r.Context(), authz.Target{Action: action, Resource: resource})
		if err != nil {
			authz.WriteError(w, r, err, slog.Default())
			return
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
