// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package publicapi

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"k8s.io/client-go/discovery"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	"sigs.k8s.io/controller-runtime/pkg/manager/signals"

	"github.com/dsx-ai-factory/nvke/auth/authn"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

// Run parses common flags, mounts the command's public surface, and serves it until shutdown.
func Run(version string, surface Surface, cfg resource.ClientConfig) error {
	address := flag.String("listen", ":8080", "HTTP listen address")
	contextName := flag.String("context", "", "Datastore kubeconfig context")
	bundleDir := flag.String("auth-dir", "", "Required authentication and authorization bundle directory")
	fieldNaming := flag.String("field-naming", "snake_case", "HTTP naming format: snake_case or camelCase")
	showVersion := flag.Bool("version", false, "Print version and exit")
	flag.Parse()

	switch *fieldNaming {
	case "snake_case":
		cfg.Naming = resource.SnakeCase
	case "camelCase":
		cfg.Naming = resource.CamelCase
	default:
		return fmt.Errorf("invalid --field-naming %q: use snake_case or camelCase", *fieldNaming)
	}
	cfg.Surface = surface.Name

	if *showVersion {
		fmt.Println(version)
		return nil
	}

	ctx := signals.SetupSignalHandler()
	authenticator, err := configureAuthorization(ctx, *bundleDir, &cfg, surface.Registrations)
	if err != nil {
		return err
	}

	datastore, err := config.GetConfigWithContext(*contextName)
	if err != nil {
		return fmt.Errorf("load datastore configuration: %w", err)
	}
	datastore.Timeout = 5 * time.Second
	cfg.Datastore = datastore
	handler, err := newHandler(surface.Registrations, cfg, authenticator)
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr: *address, Handler: handler,
		ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: time.Minute,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- server.ListenAndServe() }()
	slog.Info("serving REST API", "surface", cfg.Surface, "address", *address)
	select {
	case err := <-serveErr:
		return fmt.Errorf("serve HTTP: %w", err)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("shut down HTTP: %w", err)
		}
		return nil
	}
}

// newHandler mounts the public routes and probes behind authentication and request limits.
func newHandler(
	registrations []resource.Registration,
	cfg resource.ClientConfig,
	authenticator *authn.Authenticator,
) (http.Handler, error) {
	disco, err := discovery.NewDiscoveryClientForConfig(cfg.Datastore)
	if err != nil {
		return nil, fmt.Errorf("configure readiness discovery: %w", err)
	}
	mux := http.NewServeMux()
	for _, registration := range registrations {
		if err := registration.Mount(mux, cfg); err != nil {
			return nil, fmt.Errorf("mount %s surface: %w", cfg.Surface, err)
		}
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if _, err := disco.ServerResourcesForGroupVersionWithContext(r.Context(), "service.nvke.nvidia.com/v1"); err != nil {
			http.Error(w, "datastore unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	return authenticator.Wrap(resource.WithLimits(mux, resource.ServerOptions{Naming: cfg.Naming})), nil
}
