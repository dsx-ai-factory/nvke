// SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	pathpkg "path"
	"time"

	"github.com/getkin/kin-openapi/openapi3filter"
	oapi_middleware "github.com/oapi-codegen/nethttp-middleware"
	"github.com/swaggest/swgui/v5emb"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.temporal.io/sdk/client"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	auth "github.com/dsx-ai-factory/nvke/auth/authn"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/agent"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllerconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
	"github.com/dsx-ai-factory/nvke/controller/internal/otelx"
	"github.com/dsx-ai-factory/nvke/controller/internal/version"
)

const (
	ReadHeaderTimeout = 5 * time.Second
	versionPath       = "/api/version"
)

// Option configures NewServer and NewServerImpl.
type Option func(*options)

type options struct {
	fleetOIDC                        *controllerconfig.OIDCConfig
	allowLegacyCalicoClusterCreation bool
	nodeAgentClient                  agent.Client
	authorize                        api.StrictMiddlewareFunc
	pki                              *controllerconfig.PKIConfig
	sharedMaterialDefaultMode        db.SharedMaterialMode
}

// WithFleetOIDC sets the nvke-controller-config OIDC section new clusters are pinned from.
func WithFleetOIDC(oidc *controllerconfig.OIDCConfig) Option {
	return func(o *options) { o.fleetOIDC = oidc }
}

// WithAllowLegacyCalicoClusterCreation permits new tenant clusters to select Calico.
// Existing Calico clusters stay manageable either way. The default is false.
func WithAllowLegacyCalicoClusterCreation(allow bool) Option {
	return func(o *options) { o.allowLegacyCalicoClusterCreation = allow }
}

// WithSharedMaterialDefaultMode sets the mode a cluster create with no
// sharedMaterialMode stores: sealed or legacy. The default is sealed.
func WithSharedMaterialDefaultMode(mode db.SharedMaterialMode) Option {
	return func(o *options) { o.sharedMaterialDefaultMode = mode }
}

// WithNodeAgentClient sets the node-agent client handlers use to read live node
// state. Without it, such handlers report every node unreachable.
func WithNodeAgentClient(c agent.Client) Option {
	return func(o *options) { o.nodeAgentClient = c }
}

// WithPKI sets the nvke-controller-config pki section a cluster created with
// certificateAuthorities.signer vault is pinned from. Without it, or with
// pki.enabled false, such a request is refused.
func WithPKI(pki *controllerconfig.PKIConfig) Option {
	return func(o *options) { o.pki = pki }
}

// WithAuthorization authorizes every API operation with authorize. Without it,
// authorization is off.
func WithAuthorization(authorize api.StrictMiddlewareFunc) Option {
	return func(o *options) { o.authorize = authorize }
}

// NewServer builds the API's HTTP server. A nil authn leaves the authentication
// middleware out of the chain rather than installing one that admits everyone.
func NewServer(
	cfg config.Config,
	logger *slog.Logger,
	database db.DB,
	temporalClient client.Client,
	authn *auth.Authenticator,
	k8sReader ctrlclient.Reader,
	opts ...Option,
) (*http.Server, error) {
	m := http.NewServeMux()

	openapiSpec, err := api.GetSwagger()
	if err != nil {
		return nil, fmt.Errorf("failed to load OpenAPI spec: %w", err)
	}
	// Swagger UI loads this copy. Request validation keeps using openapiSpec,
	// which still contains the x-fern-ignore surface.
	publicSpec, err := publicOpenAPI([]byte(api.OpenapiYAML))
	if err != nil {
		return nil, fmt.Errorf("building Swagger UI OpenAPI document: %w", err)
	}
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	var strictMiddlewares []api.StrictMiddlewareFunc
	if o.authorize != nil {
		strictMiddlewares = append(strictMiddlewares, o.authorize)
	}
	serverImpl := NewServerImpl(cfg, logger, database, temporalClient, k8sReader, opts...)
	strictHandler := api.NewStrictHandlerWithOptions(serverImpl, strictMiddlewares, api.StrictHTTPServerOptions{
		RequestErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			logger.Error("OpenAPI StrictServer request error", "error", err)
			recordRejectionReason(w, rejectionReasonRequestParsingFailed)
			handleError(w, logger, err.Error(), http.StatusBadRequest)
		},
		ResponseErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			logger.Error("OpenAPI StrictServer response error", "error", err)
			handleError(w, logger, err.Error(), http.StatusInternalServerError)
		},
	})

	api.HandlerWithOptions(strictHandler, api.StdHTTPServerOptions{
		BaseRouter: m,
		BaseURL:    "/api",
		Middlewares: []api.MiddlewareFunc{
			oapi_middleware.OapiRequestValidatorWithOptions(openapiSpec, &oapi_middleware.Options{
				SilenceServersWarning: true,
				// api/openapi.yaml declares `security` globally, so without an
				// AuthenticationFunc kin-openapi answers 401 to every request,
				// even with authentication off. This makes its check a no-op.
				// Tokens are verified by the middleware wrapping this mux.
				Options: openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc},
				ErrorHandler: func(w http.ResponseWriter, message string, statusCode int) {
					logger.Error("OpenAPI middleware validation error", "message", message)
					if statusCode >= http.StatusBadRequest && statusCode < http.StatusInternalServerError {
						recordRejectionReason(w, rejectionReasonRequestValidationFailed)
					}
					handleError(w, logger, message, statusCode)
				},
			}),
			// Listed after the validator, so it runs before it.
			omitEmptyBody,
		},
		ErrorHandlerFunc: func(w http.ResponseWriter, r *http.Request, err error) {
			logger.Error("OpenAPI StdServer error", "error", err)
			statusCode := stdServerErrorStatus(err)
			if statusCode >= http.StatusBadRequest && statusCode < http.StatusInternalServerError {
				recordRejectionReason(w, rejectionReasonRequestParsingFailed)
			}
			handleError(w, logger, err.Error(), statusCode)
		},
	})

	m.HandleFunc("GET /openapi.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		if _, err := w.Write([]byte(api.OpenapiYAML)); err != nil {
			logger.Error("Failed to write /openapi.yaml response", "error", err)
		}
	})

	m.HandleFunc("GET /openapi-public.yaml", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		if _, err := w.Write(publicSpec); err != nil {
			logger.Error("Failed to write /openapi-public.yaml response", "error", err)
		}
	})

	m.HandleFunc("GET "+versionPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := map[string]any{
			"version":           version.Version,
			"temporalNamespace": cfg.TemporalNamespace,
		}
		if err := json.NewEncoder(w).Encode(resp); err != nil {
			logger.Error("Failed to write /api/version response", "error", err)
		}
	})

	m.Handle("/api/docs/", v5emb.New("Controller API", "/openapi-public.yaml", "/api/docs/"))

	// Serve a simple page at /docs with a message that the swagger UI is now at /api/docs
	m.HandleFunc("/docs", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`The Swagger UI is now at /api/docs/`)); err != nil {
			logger.Error("Failed to write /docs response", "error", err)
		}
	})

	hc := newHealthChecker(logger, database, temporalClient)
	m.HandleFunc("GET "+healthz, hc.healthz)
	m.HandleFunc("GET "+readyz, hc.readyz)

	// Built inside out: each assignment wraps the handler the previous one
	// produced, so the order below is the reverse of the order a request meets.
	// A request runs
	//
	//	request log state -> tracing -> logging -> authentication -> managed-by -> mux
	//
	// Authentication precedes managed-by so an unauthenticated caller never
	// reaches it, and follows logging so a rejection still produces the usual
	// request/response pair. Tracing still wraps request handling, so rejected
	// requests are spans. Request log state is added before tracing so logging can pass
	// the instrumented request directly to the mux, preserving its matched route
	// for the HTTP span name. TestDisabledServerLogsTheManagedByRejection pins the
	// logging and managed-by order.
	handler := managedByMiddleware(cfg.ManagedByK8sPlatform, logger)(m)
	if authn != nil {
		handler = authn.Wrap(handler)
	}
	handler = otelx.ExposeTraceID(loggingMiddleware(handler, logger))
	handler = otelhttp.NewHandler(handler, "cloud-workflow-engine",
		otelhttp.WithFilter(func(r *http.Request) bool {
			// Skip operational probes (/healthz, /readyz, /metrics) and the version
			// probe. /metrics is served on a separate listen address today, but is
			// excluded here too so it stays consistent with isOperationalPath.
			path := pathpkg.Clean(r.URL.Path)
			return !isOperationalPath(path) && path != versionPath
		}),
	)
	handler = requestLogStateMiddleware(handler)

	srv := &http.Server{
		Addr:              cfg.ServerListenAddress,
		Handler:           handler,
		ReadHeaderTimeout: ReadHeaderTimeout,
	}

	return srv, nil
}

// omitEmptyBody drops the Content-Type of a request whose body is empty, so the request validator treats the body
// as omitted. The generated handlers read a request with Content-Length 0 as having no body, but kin-openapi
// v0.154.0 decodes an empty body that names a documented media type, so an optional JSON body sent empty, as by
// DELETE /nodes/{nodeID} with Content-Type: application/json, was refused as invalid JSON.
func omitEmptyBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength == 0 {
			r.Header.Del("Content-Type")
		}
		next.ServeHTTP(w, r)
	})
}

// stdServerErrorStatus maps oapi-codegen-generated request-parsing errors to
// HTTP 400 (client errors) and falls back to HTTP 500 for everything else.
func stdServerErrorStatus(err error) int {
	var (
		invalidParamFormat    *api.InvalidParamFormatError
		unmarshalingParam     *api.UnmarshalingParamError
		requiredParam         *api.RequiredParamError
		requiredHeader        *api.RequiredHeaderError
		tooManyValuesForParam *api.TooManyValuesForParamError
		unescapedCookieParam  *api.UnescapedCookieParamError
	)
	switch {
	case errors.As(err, &invalidParamFormat),
		errors.As(err, &unmarshalingParam),
		errors.As(err, &requiredParam),
		errors.As(err, &requiredHeader),
		errors.As(err, &tooManyValuesForParam),
		errors.As(err, &unescapedCookieParam):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

func handleError(w http.ResponseWriter, logger *slog.Logger, message string, statusCode int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(
		api.GenericError{Message: message},
	); err != nil {
		logger.Error("Failed to encode error response", "error", err)
	}
}

func NewServerImpl(
	cfg config.Config,
	logger *slog.Logger,
	database db.DB,
	temporalClient client.Client,
	k8sReader ctrlclient.Reader,
	opts ...Option,
) *serverImpl {
	var o options
	for _, opt := range opts {
		opt(&o)
	}

	nodePoolService := NewNodePoolService(
		logger,
		database,
		cfg.Teleport,
		cfg.SupportedInfraProviders,
	)
	nodePoolService.allowlistedLabelKeys = cfg.NodeMetadataAllowlistedLabelKeys
	nodePoolService.machineAllowlistedLabelKeys = cfg.MachineMetadataAllowlistedLabelKeys
	nodePoolService.machineAllowlistedAnnotationKeys = cfg.MachineMetadataAllowlistedAnnotationKeys
	nodePoolService.releaseReader = k8sReader

	clusterService := NewClusterService(
		logger,
		database,
		nodePoolService,
		cfg.Teleport,
		cfg.NvkeOIDCAuth.Enabled,
		cfg.SupportedInfraProviders,
		o.allowLegacyCalicoClusterCreation,
		cfg.NodeAgent.UpdateMethod,
	)
	clusterService.allowlistedLabelKeys = cfg.NodeMetadataAllowlistedLabelKeys
	clusterService.machineAllowlistedLabelKeys = cfg.MachineMetadataAllowlistedLabelKeys
	clusterService.machineAllowlistedAnnotationKeys = cfg.MachineMetadataAllowlistedAnnotationKeys
	clusterService.fleetOIDC = o.fleetOIDC
	clusterService.nodeAgentClient = o.nodeAgentClient
	clusterService.sharedMaterialDefaultMode = o.sharedMaterialDefaultMode
	clusterService.allowControlPlaneWithoutVIP = cfg.AllowControlPlaneWithoutVIP
	clusterService.releaseReader = k8sReader
	clusterService.k8sClient = k8sReader
	clusterService.managementNamespace = cfg.ManagementNamespaceOrDefault()
	clusterService.selfAdoptionEnabled = cfg.ClusterSelfAdoptionEnabled
	clusterService.pki = o.pki
	// The deployment template carries no token source; each request overlays the
	// pool's.
	nodes.PinAgentProfile(&clusterService.nodeAgentProfile, cfg, nil)
	nodes.PinAgentProfile(&nodePoolService.nodeAgentProfile, cfg, nil)

	nodeService := NewNodeService(logger, database)
	nodeService.allowControlPlaneWithoutVIP = cfg.AllowControlPlaneWithoutVIP

	return &serverImpl{
		clusterService:       *clusterService,
		nodePoolService:      *nodePoolService,
		nodeSetService:       *NewNodeSetService(logger, database, temporalClient),
		nodeService:          *nodeService,
		releaseService:       *NewReleaseService(logger, k8sReader),
		configProfileService: *NewConfigProfileService(cfg, logger),
	}
}

type serverImpl struct {
	clusterService
	nodePoolService
	nodeSetService
	nodeService
	releaseService
	configProfileService
}
