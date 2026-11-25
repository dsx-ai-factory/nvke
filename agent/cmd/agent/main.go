// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/spiffe/go-spiffe/v2/spiffetls/tlsconfig"
	"github.com/spiffe/go-spiffe/v2/svid/jwtsvid"
	"github.com/spiffe/go-spiffe/v2/workloadapi"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	server "github.com/dsx-ai-factory/nvke/agent/internal/agent"
	"github.com/dsx-ai-factory/nvke/agent/internal/externalmtls"
	"github.com/dsx-ai-factory/nvke/agent/internal/grpcserver"
	"github.com/dsx-ai-factory/nvke/agent/internal/tlsjwt"
	"github.com/dsx-ai-factory/nvke/agent/internal/vaultjwt"
	"github.com/dsx-ai-factory/nvke/agent/pkg/dsxidentity"
)

const (
	DefaultNodeServerListenPort = "15005"

	// auditLogFileMode is the mode main creates the audit log with, and the
	// mode validateAuditLogPath creates its throwaway probe with, so the two
	// cannot disagree about whether a path is usable.
	auditLogFileMode = 0o644

	// authModeSPIFFEMTLS serves gRPC over SPIFFE mTLS alone: the agent's X.509
	// SVID is its identity to the controller.
	authModeSPIFFEMTLS = "spiffe-mtls"
	// authModeTLSJWT adds the pre-gRPC authentication exchange on top of the
	// secure base transport. The agent sends a DSX identity token once the
	// handshake has authenticated the controller.
	authModeTLSJWT = "tls-jwt"

	// defaultDSXIdentityTimeout bounds one token-exchange call. It sits well
	// inside tlsjwt.HandshakeTimeout so a slow exchange fails the exchange
	// rather than the whole handshake deadline.
	defaultDSXIdentityTimeout = 10 * time.Second
)

// VERSION is set at build time via: -ldflags "-X main.VERSION=<version>"
// Keep it as variable or things are going to break
//
// "dev", not the zero value, so a build with no -X says so. Empty, it printed
// "NVKE Agent Version: " and registered an empty version, which reads as a
// display bug instead of a missing stamp.
var VERSION = "dev"

// envOr returns the value of the named environment variable, or fallback when unset/empty.
func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// registerControllerClientCABundleFlag registers --nvke-controller-client-ca-bundle,
// which defaults to NVKE_CONTROLLER_CLIENT_CA_BUNDLE.
func registerControllerClientCABundleFlag(fs *flag.FlagSet) *string {
	return fs.String(
		"nvke-controller-client-ca-bundle",
		envOr("NVKE_CONTROLLER_CLIENT_CA_BUNDLE", ""),
		fmt.Sprintf("PEM CA bundle verifying the controller's client certificate. Setting it selects external mTLS "+
			"instead of SPIFFE mTLS and requires --grpc-auth-mode=%s. The controller's certificate must also carry "+
			"the URI SAN %s. Also set via NVKE_CONTROLLER_CLIENT_CA_BUNDLE", authModeTLSJWT, externalmtls.ControllerURI),
	)
}

// AgentConfig centralizes configuration previously stored in globals.
// It is passed explicitly to functions instead of relying on package-level state.
// TODO:  May want to move this and define it in the agent package, and just
// pass the full config to NewAgent but for now beyond the scope of this commit :)
type AgentConfig struct {
	Version                  string
	NodeServerListenPort     string
	MLX5Rescan               bool
	BundleServerURL          string
	IndexFileURL             string
	CniImageRegistry         string
	AuditLogger              *slog.Logger
	ScriptExecutionLogger    *slog.Logger
	DisableMTLS              bool
	SPIFFESocketPath         string
	GRPCAuthMode             string
	DSXIdentityExchangeURL   string
	DSXIdentityCABundle      string
	DSXIdentityMetadataURL   string
	DSXIdentityTimeout       time.Duration
	ControllerClientCABundle string
	ControllerAudience       string
	ControlPlaneEndpointGate server.ControlPlaneEndpointGate
	AuditLogFileName         string
}

// validateConfig rejects settings this agent cannot start with, so a
// misconfiguration fails here rather than at the listener or the first
// handshake.
func validateConfig(cfg AgentConfig) error {
	if err := validateListenPort(cfg.NodeServerListenPort); err != nil {
		return err
	}
	if err := validateAuditLogPath(cfg.AuditLogFileName); err != nil {
		return err
	}
	if err := validateAuthConfig(cfg); err != nil {
		return err
	}
	return validateEndpointGateConfig(cfg.ControlPlaneEndpointGate)
}

// validateAuditLogPath rejects a path main could not open for the audit log,
// which it treats as fatal. A missing file is created the way main creates it
// and then removed again, because a candidate argument list may still be
// rejected and a validation run should leave nothing behind.
func validateAuditLogPath(path string) error {
	if path == "" {
		return errors.New("--audit-log-file must not be empty")
	}

	info, err := os.Stat(path)
	switch {
	case err == nil:
		if info.IsDir() {
			return fmt.Errorf("--audit-log-file %q is a directory", path)
		}
		// A FIFO, device or socket is not an audit log, and opening a reader-less
		// FIFO write-only blocks forever -- here, and again at every startup.
		if !info.Mode().IsRegular() {
			return fmt.Errorf("--audit-log-file %q is not a regular file", path)
		}
		f, openErr := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, auditLogFileMode)
		if openErr != nil {
			return fmt.Errorf("--audit-log-file %q cannot be appended to: %w", path, openErr)
		}
		return f.Close()
	case os.IsNotExist(err):
		// An existing parent directory is not enough: it may be read-only, or on
		// a read-only filesystem. O_EXCL keeps the probe from adopting a file
		// something else created since the stat above.
		f, createErr := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_EXCL|os.O_WRONLY, auditLogFileMode)
		if createErr != nil {
			return fmt.Errorf("--audit-log-file %q cannot be created: %w", path, createErr)
		}
		if closeErr := f.Close(); closeErr != nil {
			return fmt.Errorf("--audit-log-file %q cannot be created: %w", path, closeErr)
		}
		// A probe left behind is the file main would have created anyway, so a
		// failed removal does not make the path unusable.
		_ = os.Remove(path)
		return nil
	default:
		return fmt.Errorf("--audit-log-file %q cannot be used: %w", path, err)
	}
}

// validateListenPort rejects a port net.Listen could not bind, and port 0,
// which would bind an arbitrary port the controller cannot find.
func validateListenPort(port string) error {
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("--secure-server-port must be a number from 1 to 65535, got %q", port)
	}
	return nil
}

// validateAuthConfig rejects authentication settings that cannot work, so a
// misconfigured agent fails at startup with a readable message instead of
// failing every handshake.
func validateAuthConfig(cfg AgentConfig) error {
	if cfg.ControllerAudience != "" && cfg.ControllerAudience != tlsjwt.ControllerAudience && cfg.ControllerAudience != tlsjwt.LegacyControllerAudience {
		return fmt.Errorf("--controller-audience must be %q or %q", tlsjwt.ControllerAudience, tlsjwt.LegacyControllerAudience)
	}
	if cfg.ControllerClientCABundle != "" {
		if cfg.DisableMTLS {
			return errors.New("--nvke-controller-client-ca-bundle cannot be combined with --disable-mtls: " +
				"there is no TLS handshake in which to verify the controller certificate")
		}
		// The controller does not verify the self-signed certificate the agent
		// serves in this mode, so without the identity token nothing
		// authenticates the agent to the controller.
		if cfg.GRPCAuthMode != authModeTLSJWT {
			return fmt.Errorf("--nvke-controller-client-ca-bundle requires --grpc-auth-mode=%s: "+
				"the controller cannot otherwise authenticate the agent", authModeTLSJWT)
		}
	}

	switch cfg.GRPCAuthMode {
	case authModeSPIFFEMTLS:
		if cfg.DSXIdentityMetadataURL != "" {
			return fmt.Errorf("--dsx-identity-metadata-url requires --grpc-auth-mode=%s", authModeTLSJWT)
		}
		return nil
	case authModeTLSJWT:
		if cfg.DisableMTLS {
			return fmt.Errorf("--grpc-auth-mode=%s cannot be combined with --disable-mtls: "+
				"the agent must authenticate the controller before it sends an identity token", authModeTLSJWT)
		}
		if cfg.DSXIdentityExchangeURL != "" && cfg.DSXIdentityMetadataURL != "" {
			return errors.New("--dsx-identity-exchange-url and --dsx-identity-metadata-url are mutually exclusive")
		}
		if cfg.DSXIdentityExchangeURL == "" && cfg.DSXIdentityMetadataURL == "" {
			return fmt.Errorf("--grpc-auth-mode=%s requires --dsx-identity-exchange-url or --dsx-identity-metadata-url", authModeTLSJWT)
		}
		// A VM has no SPIRE agent, so without the CA bundle the agent would
		// have no certificate to serve the controller.
		if cfg.DSXIdentityMetadataURL != "" && cfg.ControllerClientCABundle == "" {
			return errors.New("--dsx-identity-metadata-url requires --nvke-controller-client-ca-bundle: " +
				"there is no SPIRE agent to provide the agent's server certificate")
		}
		if cfg.DSXIdentityMetadataURL != "" {
			return nil
		}
		// The exchange client applies these checks when the server starts, where
		// a rejection costs the node its connection to the controller.
		return dsxidentity.ValidateExchangeConfig(cfg.DSXIdentityExchangeURL, cfg.DSXIdentityCABundle, cfg.DSXIdentityTimeout)
	default:
		return fmt.Errorf("--grpc-auth-mode must be %q or %q, got %q",
			authModeSPIFFEMTLS, authModeTLSJWT, cfg.GRPCAuthMode)
	}
}

// registerControlPlaneEndpointGateFlags registers the flags of the control plane
// endpoint gate. The function it returns reads them once fs is parsed.
func registerControlPlaneEndpointGateFlags(fs *flag.FlagSet) func() server.ControlPlaneEndpointGate {
	file := fs.String("control-plane-endpoint-gate-file", "",
		"Absolute path of the control plane endpoint gate file. Before an operation that withdraws this control plane node, "+
			"the agent creates the file so that the health check of a load balancer the node does not run fails for this node, "+
			"and it removes the file afterwards. Requires --control-plane-endpoint-backend-interface. Empty means no gate")
	backendInterface := fs.String("control-plane-endpoint-backend-interface", "",
		"Interface on which the connections of the load balancer arrive. After the gate closes, the agent closes the established "+
			"connections of remote clients on the IPv4 address of this interface and port 6443, and checks that no new one arrives. "+
			"Example: eth0")
	settle := fs.Duration("control-plane-endpoint-gate-settle", 10*time.Second,
		"Time the agent waits after it closes the gate and before it closes the established connections, "+
			"so the load balancer can stop sending new connections to this node")
	return func() server.ControlPlaneEndpointGate {
		return server.ControlPlaneEndpointGate{File: strings.TrimSpace(*file), BackendInterface: strings.TrimSpace(*backendInterface), Settle: *settle}
	}
}

// validateEndpointGateConfig rejects gate settings that cannot work, for the
// reason validateAuthConfig exists: a half configured gate would otherwise fail
// each withdrawal, at the moment an operation is about to start.
func validateEndpointGateConfig(gate server.ControlPlaneEndpointGate) error {
	switch {
	case gate.Settle < 0:
		return errors.New("--control-plane-endpoint-gate-settle must not be negative")
	case gate.File == "" && gate.BackendInterface != "":
		return errors.New("--control-plane-endpoint-backend-interface requires --control-plane-endpoint-gate-file")
	case gate.File == "":
		return nil
	case !filepath.IsAbs(gate.File):
		// The health check has to mean the same file whatever directory the agent starts in.
		return fmt.Errorf("--control-plane-endpoint-gate-file must be an absolute path, got %q", gate.File)
	case namesDirectory(gate.File) || isDirectory(gate.File):
		// The agent renames the gate file into place, and a rename cannot replace a directory.
		return fmt.Errorf("--control-plane-endpoint-gate-file must not be a directory, got %q", gate.File)
	case gate.BackendInterface == "":
		// The agent could close the gate, but not the connections, and it could not verify the quiet window.
		return errors.New("--control-plane-endpoint-gate-file requires --control-plane-endpoint-backend-interface")
	}
	return nil
}

// namesDirectory reports whether path can only name a directory: it ends with a
// separator, or its last element is "." or "..". Nothing has to exist there. The
// first close of the gate would make a directory at such a path, because the
// agent creates the folder of the gate file before it renames the file into place.
func namesDirectory(path string) bool {
	if strings.HasSuffix(path, string(filepath.Separator)) {
		return true
	}
	last := filepath.Base(path)
	return last == "." || last == ".."
}

// isDirectory reports whether path exists and is a directory. A path that does
// not exist is not one: no gate file is the open gate, which is what the agent
// finds at a normal start.
func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func Bootstrap(kubeVersion string) error {
	versionResponse, err := GetVersionInfo()
	if err == nil {
		slog.Info("existing kubeadm version info", "version", versionResponse)
		return nil
	}

	if !strings.Contains(err.Error(), "not found") {
		slog.Error("kubeadm version not found")
		return err
	}

	slog.Info("executing /usr/local/nvke/bin/bootstrap.sh", "kubeVersion", kubeVersion)
	cmd := exec.Command("/usr/local/nvke/bin/bootstrap.sh", kubeVersion)

	output, err := cmd.CombinedOutput()
	if err != nil {
		bootstrapErr := fmt.Errorf("kubeadm bootstrap failed.  Error: %v, Output: %s", err, output)
		slog.Error("kubeadm bootstrap failed", "err", bootstrapErr)
		return bootstrapErr
	}

	// We need to rotate any state file that exists, since kubeadm not-found we start over...
	slog.Info("kubeadm installed successfully, node is initialized and ready to join a cluster.")
	return nil
}

func GetVersionInfo() (string, error) {
	// Make sure kubeadm exists...
	cmd := exec.Command("kubeadm", "version", "-o", "short")
	out, err := cmd.CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "not found") {
			return "", errors.New("kubeadm not found")
		}
		return "", err
	}
	version := bytes.TrimSpace(out)
	return string(version), nil
}

// callerPathPrefixes are the SPIFFE ID paths permitted to drive this agent, matched
// as prefixes: "/nke-service/" does not admit "/nke-service-evil/". Both name the
// same callers -- NVKE is migrating its IDs onto the tenant grammar, and agents have
// to accept the old form until the ClusterSPIFFEID template changes and the new one
// after. Drop "/nke-service/" once nothing issues it.
var callerPathPrefixes = []string{
	"/tenant/nvke/service/",
	"/nvke-service/",
	"/nke-service/",
	"/tenant/nke/service/",
}

// authorizeClient returns the matcher deciding which peer SPIFFE IDs may call this
// agent: same trust domain, and a path under callerPathPrefixes.
func authorizeClient(agentTrustDomain string) func(spiffeid.ID) error {
	return func(clientID spiffeid.ID) error {
		if clientID.TrustDomain().Name() != agentTrustDomain {
			return errors.New("unauthorized: trust domain mismatch")
		}
		for _, prefix := range callerPathPrefixes {
			if strings.HasPrefix(clientID.Path(), prefix) {
				return nil
			}
		}
		return fmt.Errorf("unauthorized: path %q does not start with one of %s",
			clientID.Path(), strings.Join(callerPathPrefixes, ", "))
	}
}

// buildServerTLSConfig selects how the agent authenticates the controller.
// A controller client CA bundle means the controller presents an externally
// issued certificate; otherwise the controller is a SPIFFE workload.
func buildServerTLSConfig(ctx context.Context, cfg AgentConfig) (*tls.Config, error) {
	if cfg.ControllerClientCABundle != "" {
		slog.Info("setting up external mTLS for gRPC", "controller_client_ca_bundle", cfg.ControllerClientCABundle)
		return externalmtls.ServerConfig(cfg.ControllerClientCABundle)
	}

	slog.Info("setting up SPIFFE mTLS for gRPC")
	return buildSpiffeMtlsConfig(ctx, cfg.SPIFFESocketPath)
}

func buildSpiffeMtlsConfig(ctx context.Context, socketPath string) (*tls.Config, error) {
	source, err := workloadapi.NewX509Source(ctx, workloadapi.WithClientOptions(workloadapi.WithAddr(socketPath)))
	if err != nil {
		return nil, fmt.Errorf("failed to create x509 source: %w", err)
	}

	svid, err := source.GetX509SVID()
	if err != nil {
		return nil, fmt.Errorf("failed to get x509 SVID: %w", err)
	}

	agentTrustDomain := svid.ID.TrustDomain().Name()

	authorizer := tlsconfig.AdaptMatcher(authorizeClient(agentTrustDomain))

	return tlsconfig.MTLSServerConfig(source, source, authorizer), nil
}

// buildTLSJWTCredentials wraps base with the pre-gRPC authentication exchange.
// It builds the token source but does not mint a token: the first connection
// does that, so an unreachable SPIRE or DSX Identity leaves the agent listening
// and failing handshakes rather than refusing to start.
func buildTLSJWTCredentials(
	ctx context.Context,
	cfg AgentConfig,
	base credentials.TransportCredentials,
) (credentials.TransportCredentials, error) {
	audience := cfg.ControllerAudience
	if audience == "" {
		audience = tlsjwt.LegacyControllerAudience
	}
	tokens, err := buildTokenSource(ctx, cfg, audience)
	if err != nil {
		return nil, err
	}

	return tlsjwt.NewServerCredentials(base, tokens, slog.Default())
}

func buildTokenSource(ctx context.Context, cfg AgentConfig, audience string) (tlsjwt.TokenSource, error) {
	if cfg.DSXIdentityMetadataURL != "" {
		metadata, err := tlsjwt.NewMetadataClient(cfg.DSXIdentityMetadataURL, cfg.DSXIdentityTimeout)
		if err != nil {
			return nil, fmt.Errorf("failed to create dsx metadata service client: %w", err)
		}
		tokens, err := tlsjwt.NewMetadataTokenSource(metadata, audience)
		if err != nil {
			return nil, fmt.Errorf("failed to create node-agent token source: %w", err)
		}
		return tokens, nil
	}

	jwtSource, err := workloadapi.NewJWTSource(ctx, workloadapi.WithClientOptions(workloadapi.WithAddr(cfg.SPIFFESocketPath)))
	if err != nil {
		return nil, fmt.Errorf("failed to create jwt-svid source: %w", err)
	}

	exchanger, err := dsxidentity.NewExchangeClient(cfg.DSXIdentityExchangeURL, cfg.DSXIdentityCABundle, cfg.DSXIdentityTimeout)
	if err != nil {
		return nil, fmt.Errorf("failed to create dsx identity exchange client: %w", err)
	}

	tokens, err := tlsjwt.NewCachingTokenSource(tlsjwt.WorkloadAPISVIDs(jwtSource), exchanger, audience)
	if err != nil {
		return nil, fmt.Errorf("failed to create node-agent token source: %w", err)
	}
	return tokens, nil
}

func logAuditEvent(logger *slog.Logger, ctx context.Context, method string, startedAt time.Time, err error) {
	client := "Unavailable"
	clientAddress := "Unavailable"
	errorResponse := "nil"

	if md, ok := metadata.FromIncomingContext(ctx); ok {
		if userAgents := md.Get("user-agent"); len(userAgents) > 0 {
			client = userAgents[0]
		}
	}
	if p, ok := peer.FromContext(ctx); ok {
		clientAddress = p.Addr.String()
	}
	if err != nil {
		errorResponse = err.Error()
	}

	attrs := []slog.Attr{
		slog.String("method", method),
		slog.String("error", errorResponse),
		slog.String("user-agent", client),
		slog.String("client-address", clientAddress),
		slog.Int64("duration_ms", time.Since(startedAt).Milliseconds()),
	}
	if spanContext := trace.SpanContextFromContext(ctx); spanContext.IsValid() {
		attrs = append(attrs,
			slog.String("trace_id", spanContext.TraceID().String()),
			slog.String("span_id", spanContext.SpanID().String()),
		)
	}

	logger.LogAttrs(ctx, slog.LevelInfo, "grpc request received", attrs...)
}

// newAuditLogUnaryInterceptor returns an interceptor that logs unary audit events using the provided logger.
func newAuditLogUnaryInterceptor(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req any,
		method *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		startedAt := time.Now()
		response, err := handler(ctx, req)
		logAuditEvent(logger, ctx, method.FullMethod, startedAt, err)
		return response, err
	}
}

// newAuditLogStreamInterceptor returns an interceptor that logs streaming audit events using the provided logger.
func newAuditLogStreamInterceptor(logger *slog.Logger) grpc.StreamServerInterceptor {
	return func(server any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		startedAt := time.Now()
		err := handler(server, stream)
		logAuditEvent(logger, stream.Context(), info.FullMethod, startedAt, err)
		return err
	}
}

func newGRPCServerOptions(auditLogger *slog.Logger) []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.StatsHandler(otelgrpc.NewServerHandler(
			otelgrpc.WithPropagators(propagation.TraceContext{}),
			otelgrpc.WithTracerProvider(noop.NewTracerProvider()),
		)),
		grpc.UnaryInterceptor(newAuditLogUnaryInterceptor(auditLogger)),
		grpc.StreamInterceptor(newAuditLogStreamInterceptor(auditLogger)),
	}
}

func startSecureServer(ctx context.Context, cfg AgentConfig, agentServer *server.NodeAgentServer, auditLogger *slog.Logger) {
	serverOptions := newGRPCServerOptions(auditLogger)

	if !cfg.DisableMTLS {
		tlsCfg, err := buildServerTLSConfig(ctx, cfg)
		if err != nil {
			slog.Error("failed to build the gRPC server TLS config", "err", err)
			os.Exit(1)
		}

		var transportCredentials credentials.TransportCredentials = credentials.NewTLS(tlsCfg)
		if cfg.GRPCAuthMode == authModeTLSJWT {
			slog.Info("adding TLS/JWT authentication to gRPC",
				"exchange_endpoint", cfg.DSXIdentityExchangeURL, "metadata_service", cfg.DSXIdentityMetadataURL)
			transportCredentials, err = buildTLSJWTCredentials(ctx, cfg, transportCredentials)
			if err != nil {
				slog.Error("failed to build TLS/JWT credentials", "err", err)
				os.Exit(1)
			}
		}
		serverOptions = append(serverOptions, grpc.Creds(transportCredentials))
	}

	s := grpc.NewServer(serverOptions...)

	grpcserver.Register(s, agentServer)

	// Put back any static-pod manifest an operation parked and then died
	// without restoring, before the listening port is even open. A node that
	// lost its agent mid-defragmentation is out of the control plane until this
	// runs, so it goes ahead of anything that would let a caller send the next
	// instruction to a node still in that state.
	//
	// The bound covers the worst case with room to spare: three waits at the
	// per-pod start timeout of a minute each, one each for kube-apiserver and
	// kube-vip plus the VIP returning to loopback. Serving late beats not
	// serving, so overrunning it logs and carries on rather than exiting.
	reconcileCtx, cancelReconcile := context.WithTimeout(ctx, 5*time.Minute)
	if err := agentServer.ReconcileInterruptedStaticPodParks(reconcileCtx); err != nil {
		slog.Error("failed to restore static-pod manifests parked by an interrupted operation", "err", err)
	}
	cancelReconcile()

	lis, err := net.Listen("tcp", fmt.Sprintf(":%s", cfg.NodeServerListenPort))
	if err != nil {
		log.Fatalf("failed to listen: %v", err)
	}

	agentServer.NodeStatus.ListenStatus = "listening on port " + cfg.NodeServerListenPort
	slog.Info("persisting status with listenStatus update")
	agentServer.Persister.Persist(agentServer.NodeStatus) //nolint:errcheck
	if err := s.Serve(lis); err != nil {
		log.Fatalf("failed to serve: %v", err)
	}
	agentServer.Persister.Persist(agentServer.NodeStatus) //nolint:errcheck
}

func initializeNodeServer(cfg AgentConfig) *server.NodeAgentServer {
	slog.Info("running initializeNodeServer with the following config",
		"CONFIG",
		cfg)
	agentServer := server.NewNodeAgentServer(cfg.MLX5Rescan, cfg.BundleServerURL, cfg.IndexFileURL, cfg.CniImageRegistry)
	agentServer.ScriptExecutionLogger = cfg.ScriptExecutionLogger
	// Reject a candidate AGENT_ARGS list this binary could not parse, while the
	// controller can still reach the node.
	agentServer.ValidateArgs = validateAgentArgs
	// The SPIRE RPCs read SVIDs from the socket whether or not the gRPC server uses mTLS.
	agentServer.SPIFFESocketPath = cfg.SPIFFESocketPath
	agentServer.ControlPlaneEndpointGate = cfg.ControlPlaneEndpointGate
	agentServer.VaultJWTSource = func() (vaultjwt.FetchFunc, error) { return newVaultJWTFetcher(cfg) }
	agentServer.NodeStatus.ListenStatus = "pending"
	if err := agentServer.Persister.Persist(agentServer.NodeStatus); err != nil {
		slog.Error("failed to persist initial status", "err", err)
	}

	agentServer.NodeStatus.AgentVersion = cfg.Version
	return agentServer
}

// errMetadataServiceIdentity explains why an agent that takes its token from the DSX metadata service has no Vault
// JWT fetcher.
var errMetadataServiceIdentity = errors.New("external PKI is not supported yet on a node whose agent takes its token " +
	"from the DSX metadata service: DSX, not NVKE, registers that identity, with no cluster in it, so the cluster's " +
	"Vault role would refuse it")

// newVaultJWTFetcher returns the fetcher of the JWT the agent presents to Vault for external PKI, matching how it
// gets the controller's token: SPIRE's JWT-SVID exchanged through DSX Identity, or SPIRE's JWT-SVID itself. It reads
// configuration only; nothing is fetched until the fetcher is called. An agent that takes its token from the DSX
// metadata service has none.
func newVaultJWTFetcher(cfg AgentConfig) (vaultjwt.FetchFunc, error) {
	svids := tlsjwt.WorkloadAPISVIDs(workloadAPIJWTSVIDs{socketPath: cfg.SPIFFESocketPath})
	switch {
	case cfg.DSXIdentityMetadataURL != "":
		return nil, errMetadataServiceIdentity
	case cfg.DSXIdentityExchangeURL != "":
		exchanger, err := dsxidentity.NewExchangeClient(cfg.DSXIdentityExchangeURL, cfg.DSXIdentityCABundle, cfg.DSXIdentityTimeout)
		if err != nil {
			return nil, fmt.Errorf("creating dsx identity exchange client: %w", err)
		}
		return vaultjwt.ThroughExchange(svids, exchanger), nil
	default:
		return vaultjwt.FromSPIRE(svids), nil
	}
}

// workloadAPIJWTSVIDs fetches each JWT-SVID with its own Workload API call, so the agent holds no connection to
// SPIRE for a token it needs only when a cluster's CAs are signed.
type workloadAPIJWTSVIDs struct{ socketPath string }

func (w workloadAPIJWTSVIDs) FetchJWTSVID(ctx context.Context, params jwtsvid.Params) (*jwtsvid.SVID, error) {
	return workloadapi.FetchJWTSVID(ctx, params, workloadapi.WithAddr(w.socketPath))
}

func RunNodeStartup(cfg AgentConfig) (*server.NodeAgentServer, error) {
	slog.Info("running NodeStartup...")
	agentServer := initializeNodeServer(cfg)

	cmd := exec.Command("swapoff", "-a")
	_, err := cmd.CombinedOutput()
	if err != nil {
		slog.Error("failed to disable swap", "err", err)
	}
	return agentServer, nil
}

type fanoutOutput struct {
	name   string
	writer io.Writer
}

type fanoutWriter struct {
	outputs     []fanoutOutput
	diagnostics *slog.Logger
}

// Write attempts every output even if an earlier one fails. Returning the full
// input length prevents callers from retrying and duplicating a record in the
// outputs that succeeded; the joined error still reports any failed copies.
func (w fanoutWriter) Write(p []byte) (int, error) {
	var errs []error
	for i, output := range w.outputs {
		n, err := output.writer.Write(p)
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		if err != nil {
			err = fmt.Errorf("write %s audit output: %w", output.name, err)
			errs = append(errs, err)
			w.diagnostics.Error("failed to write audit output", "output", output.name, "output_index", i, "err", err)
		}
	}

	return len(p), errors.Join(errs...)
}

// newAuditLogger mirrors audit records to their durable file and the service
// output collected by journald.
func newAuditLogger(fileOutput, serviceOutput io.Writer, diagnostics *slog.Logger) *slog.Logger {
	return slog.New(slog.NewJSONHandler(fanoutWriter{
		outputs: []fanoutOutput{
			{name: "file", writer: fileOutput},
			{name: "service", writer: serviceOutput},
		},
		diagnostics: diagnostics,
	}, nil))
}

// agentFlags holds the pointers registerAgentFlags hands back, so one set of
// flag definitions backs both the real command line and the dry parse that
// validateAgentArgs runs over a candidate list.
type agentFlags struct {
	disableMLX5Rescan        *bool
	disableMTLS              *bool
	spiffeSocketPath         *string
	grpcAuthMode             *string
	dsxIdentityExchangeURL   *string
	dsxIdentityCABundle      *string
	dsxIdentityTimeout       *time.Duration
	controllerClientCABundle *string
	versionFlag              *bool
	auditLogFileName         *string
	secureServerPort         *string
	bundleServerURL          *string
	indexFileURL             *string
	cniImageRegistry         *string
	controllerAudience       *string
	dsxIdentityMetadataURL   *string
	endpointGate             func() server.ControlPlaneEndpointGate
}

// registerAgentFlags defines the agent's command-line flags on fs.
func registerAgentFlags(fs *flag.FlagSet) *agentFlags {
	f := &agentFlags{}
	f.disableMLX5Rescan = fs.Bool("disable-mlx5-rescan", false, "Disable mlx5 rescan (disables the init routine mlx5 reset proc)")
	f.disableMTLS = fs.Bool("disable-mtls", false, "Disable mTLS / use plaintext gRPC (development only)")
	f.spiffeSocketPath = fs.String("spiffe-socket-path", "unix:///tmp/spire-agent/public/api.sock", "Path to the SPIFFE workload API socket, used for the gRPC server's mTLS unless --disable-mtls is set and always for the SPIRE agent RPCs")
	f.grpcAuthMode = fs.String(
		"grpc-auth-mode",
		authModeSPIFFEMTLS,
		fmt.Sprintf("gRPC authentication mode: %q serves SPIFFE mTLS alone, %q also sends a DSX identity token "+
			"to the controller before gRPC starts", authModeSPIFFEMTLS, authModeTLSJWT),
	)
	f.dsxIdentityExchangeURL = fs.String(
		"dsx-identity-exchange-url",
		envOr("NKE_DSX_IDENTITY_EXCHANGE_URL", ""),
		"DSX Identity token-exchange endpoint, required by --grpc-auth-mode=tls-jwt. Also set via NKE_DSX_IDENTITY_EXCHANGE_URL. "+
			"Example: https://dsx-identity.example.com/v1/exchange",
	)
	f.dsxIdentityCABundle = fs.String(
		"dsx-identity-ca-bundle",
		envOr("NKE_DSX_IDENTITY_CA_BUNDLE", ""),
		"PEM CA bundle authenticating the DSX Identity endpoint. When empty, the system trust store is used. "+
			"Also set via NKE_DSX_IDENTITY_CA_BUNDLE",
	)
	f.dsxIdentityMetadataURL = fs.String(
		"dsx-identity-metadata-url",
		envOr("NKE_DSX_IDENTITY_METADATA_URL", ""),
		"DSX metadata service base URL. When set, --grpc-auth-mode=tls-jwt fetches the DSX identity token from it "+
			"instead of the SPIRE workload API and --dsx-identity-exchange-url. Requires --nvke-controller-client-ca-bundle. "+
			"Also set via NKE_DSX_IDENTITY_METADATA_URL. "+
			"Example: http://169.254.169.254",
	)
	f.dsxIdentityTimeout = fs.Duration(
		"dsx-identity-timeout",
		defaultDSXIdentityTimeout,
		"Timeout for one DSX Identity token-exchange or metadata service request",
	)
	f.controllerClientCABundle = registerControllerClientCABundleFlag(fs)
	f.versionFlag = fs.Bool("version", false, "Print the version and exit")
	f.auditLogFileName = fs.String(
		"audit-log-file",
		"/var/log/nvke-agent-audit.log",
		"The audit log file name",
	)
	f.secureServerPort = fs.String("secure-server-port", DefaultNodeServerListenPort, "The port for the gRPC server")
	f.bundleServerURL = fs.String(
		"bundle-server-url",
		envOr("NKE_BUNDLE_SERVER_URL", ""),
		"Optional bundle source URL for InstallBundle/InstallCollection(.json). Supports http://, https://, file://, or oci://. Also set via NKE_BUNDLE_SERVER_URL. Prefer apt repos when unset. Example: https://artifacts.example.com/ or oci://registry.example.com/nvke/bundles",
	)
	f.indexFileURL = fs.String(
		"index-file-url",
		envOr("NKE_BUNDLE_INDEX_URL", ""),
		"Full URL to a custom index file. When empty, derived as <bundle-server-url>/nke_bundles/ubuntu_<version>_index.json. Also set via NKE_BUNDLE_INDEX_URL",
	)
	f.cniImageRegistry = fs.String(
		"cni-image-registry",
		envOr("NKE_CNI_IMAGE_REGISTRY", ""),
		"OCI registry prefix for CNI component images (e.g. registry.example.com/nvke). When set, passed to the CNI helm chart as --set global.registry=<value>. Also set via NKE_CNI_IMAGE_REGISTRY",
	)
	f.controllerAudience = fs.String("controller-audience", tlsjwt.LegacyControllerAudience, "JWT audience: select nvke-controller once the controller accepts the renamed contract")
	f.endpointGate = registerControlPlaneEndpointGateFlags(fs)
	return f
}

// validateAgentArgs reports whether args would parse as this agent's command
// line. ReconfigureNodeAgentArgs rewrites AGENT_ARGS on a running node, and a
// list this binary cannot parse fails only at the next restart -- by which
// point the agent is gone and the controller cannot reach the node to put the
// old arguments back.
func validateAgentArgs(args []string) error {
	fs := flag.NewFlagSet("nvke-agent", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := registerAgentFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional argument %q", fs.Arg(0))
	}
	// main prints the version and exits before it serves, so an agent
	// restarted with --version never comes back.
	if *f.versionFlag {
		return errors.New("--version prints the version and exits instead of serving")
	}
	return validateConfig(agentConfigFromFlags(f))
}

// agentConfigFromFlags builds the config main runs with, minus the loggers it
// opens itself. validateAgentArgs uses it to run a candidate argument list
// through the same startup checks.
func agentConfigFromFlags(f *agentFlags) AgentConfig {
	return AgentConfig{
		Version:                  VERSION,
		NodeServerListenPort:     *f.secureServerPort,
		MLX5Rescan:               !*f.disableMLX5Rescan,
		BundleServerURL:          *f.bundleServerURL,
		IndexFileURL:             *f.indexFileURL,
		CniImageRegistry:         *f.cniImageRegistry,
		DisableMTLS:              *f.disableMTLS,
		SPIFFESocketPath:         *f.spiffeSocketPath,
		GRPCAuthMode:             *f.grpcAuthMode,
		DSXIdentityExchangeURL:   *f.dsxIdentityExchangeURL,
		DSXIdentityCABundle:      *f.dsxIdentityCABundle,
		DSXIdentityMetadataURL:   *f.dsxIdentityMetadataURL,
		DSXIdentityTimeout:       *f.dsxIdentityTimeout,
		ControllerClientCABundle: *f.controllerClientCABundle,
		ControllerAudience:       *f.controllerAudience,
		ControlPlaneEndpointGate: f.endpointGate(),
		AuditLogFileName:         *f.auditLogFileName,
	}
}

func main() {
	f := registerAgentFlags(flag.CommandLine)
	flag.Parse()

	if *f.versionFlag {
		fmt.Printf("NVKE Agent Version: %s\n", VERSION)
		os.Exit(0)
	}

	// Build config from flags and build-time vars, and reject one this agent
	// cannot start with before anything acts on it.
	cfg := agentConfigFromFlags(f)
	if err := validateConfig(cfg); err != nil {
		log.Fatalf("invalid configuration: %v", err)
	}

	auditFile, err := os.OpenFile(cfg.AuditLogFileName, os.O_APPEND|os.O_CREATE|os.O_WRONLY, auditLogFileMode)
	if err != nil {
		log.Fatalf("failed to open audit log file: %v", err)
	}
	scriptExecLogFile, err := os.OpenFile("/var/log/nvke-execute-scripts.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Fatalf("failed to open script execution log file: %v", err)
	}
	// Create audit logger, script execution logger, and default logger
	cfg.AuditLogger = newAuditLogger(auditFile, os.Stdout, slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	cfg.ScriptExecutionLogger = slog.New(slog.NewJSONHandler(scriptExecLogFile, nil))
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	slog.Info("initializing node agent and setting status")
	agentServer, err := RunNodeStartup(cfg)
	if err != nil {
		slog.Error("failed to run node startup", "err", err)
	} else {
		agentServer.Persister.Persist(agentServer.NodeStatus) //nolint:errcheck
	}
	go func() {
		slog.Info("starting server")
		startSecureServer(ctx, cfg, agentServer, cfg.AuditLogger)
	}()

	<-ctx.Done()
}
