// SPDX-License-Identifier: Apache-2.0

// This file registers public resources and exposes their types, routes and datastore capabilities.

package resource

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"

	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
)

// Registration captures a typed resource so a surface can mount several resource types.
type Registration struct {
	// Mount checks datastore capabilities and installs the registered routes.
	// Wrap the completed surface with WithLimits.
	Mount func(*http.ServeMux, ClientConfig) error
	// AuthzKind is the authorization resource name actions are built from.
	AuthzKind string
	// Patterns maps each method-qualified route this registration mounts to its operation.
	// The keys are the patterns ServeMux reports, including the {identifier} wildcard.
	Patterns    map[string]Operation
	description Description
}

// Description exposes a registration's contract without contacting the datastore.
type Description struct {
	Info       ResourceInfo
	PublicType reflect.Type
	SourceType reflect.Type
	Routes     []Route
	ReadOnly   bool
	Fields     []string
}

// Route describes one enabled HTTP operation, using the server's route table.
type Route struct {
	Operation Operation
	Method    string
	Path      string
	// Query lists the supported query parameters for this operation.
	Query []string
}

// NewRegistration binds a public collection path and authz kind to its datastore identity and enabled operations.
// Empty Verbs enables no operations. Datastore requests begin only when Mount is called.
func NewRegistration[E ResourceHandler[I], I ResourceHandler[E]](
	path, authzKind string,
	info ResourceInfo,
) Registration {
	info.Verbs = slices.Clone(info.Verbs)
	registration := Registration{
		AuthzKind: authzKind, Patterns: patternsFor(path, authzKind, info.Verbs),
		description: describe[E, I](path, info, false, nil),
	}
	registration.Mount = func(mux *http.ServeMux, cfg ClientConfig) error {
		if authzKind == "" {
			return fmt.Errorf("authz kind is required")
		}
		server, err := New[E, I](cfg, info)
		if err != nil {
			return err
		}
		return Register(mux, path, server, server, nil, cfg.Naming, info.Verbs...)
	}
	return registration
}

// patternsFor records the routes Register installs for these verbs.
func patternsFor(path, authzKind string, verbs []Operation) map[string]Operation {
	if authzKind == "" {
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

// Describe returns the resource types and routes selected by this registration.
func (r Registration) Describe() Description {
	description := r.description
	description.Info.Verbs = slices.Clone(description.Info.Verbs)
	description.Routes = slices.Clone(description.Routes)
	for i := range description.Routes {
		description.Routes[i].Query = slices.Clone(description.Routes[i].Query)
	}
	description.Fields = slices.Clone(description.Fields)
	return description
}

func describe[E, I any](path string, info ResourceInfo, readOnly bool, fields []string) Description {
	var source I
	_, versionFilter := any(source).(versionFilteredSource[I])
	description := Description{
		Info: info, PublicType: reflect.TypeFor[E](), SourceType: reflect.TypeFor[I](),
		ReadOnly: readOnly, Fields: fields,
	}
	for _, route := range resourceRoutes {
		if slices.Contains(info.Verbs, route.op) {
			description.Routes = append(description.Routes, Route{
				Operation: route.op, Method: route.method, Path: path + route.suffix,
				Query: queryParameters(route.op, len(fields) != 0, readOnly && versionFilter),
			})
		}
	}
	return description
}

// checkResource verifies served identity, scope, status and the verbs actually used by CRUDL.
// Discovery avoids requiring CRD read access. Schema validation remains the datastore's responsibility.
func checkResource(cfg *rest.Config, client *http.Client, info ResourceInfo) error {
	disco, err := discovery.NewDiscoveryClientForConfigAndClient(cfg, client)
	if err != nil {
		return fmt.Errorf("creating discovery client: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), MaxRequestTimeout)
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
