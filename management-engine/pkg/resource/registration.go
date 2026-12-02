// SPDX-License-Identifier: Apache-2.0

// This file binds public resource types to datastore operations and HTTP routes.

package resource

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
)

// Registration captures a typed resource so a surface can mount several resource types.
type Registration struct {
	// Mount checks datastore capabilities and installs the registered routes.
	// Wrap the completed surface with WithLimits.
	Mount func(*http.ServeMux, ClientConfig) error
	// Kind is the public type name, without a Public prefix. Cedar actions are built from it.
	Kind string
	// Patterns maps each method-qualified route this registration mounts to its operation.
	// The keys are the patterns ServeMux reports, including the {identifier} wildcard.
	Patterns map[string]Operation
}

// NewRegistration binds a public collection path to its datastore identity and enabled operations.
// Empty Verbs enables no operations. Datastore requests begin only when Mount is called.
func NewRegistration[E ResourceHandler[I], I ResourceHandler[E]](path string, info ResourceInfo) Registration {
	info.Verbs = slices.Clone(info.Verbs)
	kind := actionKind[E]()
	return Registration{
		Kind: kind, Patterns: patternsFor(path, kind, info.Verbs),
		Mount: func(mux *http.ServeMux, cfg ClientConfig) error {
			server, err := New[E, I](cfg, info)
			if err != nil {
				return err
			}
			return Register(mux, path, server, server, nil, cfg.Naming, info.Verbs...)
		},
	}
}

// actionKind is the Cedar kind for a public type. PublicClusterRelease authorizes as ClusterRelease.
func actionKind[T any]() string {
	return strings.TrimPrefix(reflect.TypeFor[T]().Name(), "Public")
}

// patternsFor records the routes Register installs for these verbs.
func patternsFor(path, kind string, verbs []Operation) map[string]Operation {
	if kind == "" {
		return nil
	}
	patterns := make(map[string]Operation, len(verbs))
	for _, route := range resourceRoutes {
		if slices.Contains(verbs, route.op) {
			patterns[route.pattern(path)] = route.op
		}
	}
	return patterns
}

// checkResource verifies served identity, scope, status and the verbs actually used by CRUDL.
// Discovery avoids requiring CRD read access. Schema validation remains the datastore's responsibility.
func checkResource(cfg *rest.Config, client *http.Client, info ResourceInfo) error {
	disco, err := discovery.NewDiscoveryClientForConfigAndClient(cfg, client)
	if err != nil {
		return fmt.Errorf("creating discovery client: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	resources, err := disco.ServerResourcesForGroupVersionWithContext(ctx, info.GVK.GroupVersion().String())
	if err != nil {
		return fmt.Errorf("discovering resource: %w", err)
	}
	hasResource, hasStatus := false, false
	for _, r := range resources.APIResources {
		hasStatus = hasStatus || r.Name == info.Resource+"/status"
		if r.Name != info.Resource {
			continue
		}
		hasResource = true
		if r.Kind != info.GVK.Kind || r.Namespaced != (info.Scope == Namespaced) {
			return fmt.Errorf("resource scope or kind differs from registration")
		}
		for _, op := range info.Verbs {
			verb := string(op)
			if op == OpCreate || op == OpUpdate {
				verb = "patch"
			}
			if !slices.Contains(r.Verbs, verb) ||
				(op == OpUpdate && !slices.Contains(r.Verbs, "get")) ||
				((op == OpGet || op == OpUpdate || op == OpDelete) && !slices.Contains(r.Verbs, "list")) {
				return fmt.Errorf("resource does not support %s and its required reads", op)
			}
		}
	}
	if !hasResource || resources.GroupVersion != info.GVK.GroupVersion().String() {
		return fmt.Errorf("resource version was not discovered")
	}
	if hasStatus != info.HasStatus {
		return fmt.Errorf("resource status capability differs from registration")
	}
	return nil
}
