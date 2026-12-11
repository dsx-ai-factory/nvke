// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"

	server "github.com/dsx-ai-factory/nvke/agent/internal/agent"
)

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) {
	return f(p)
}

func TestAuditLoggerMirrorsStructuredRecords(t *testing.T) {
	t.Parallel()

	var fileOutput bytes.Buffer
	var serviceOutput bytes.Buffer
	logger := newAuditLogger(&fileOutput, &serviceOutput, slog.New(slog.DiscardHandler))

	interceptor := newAuditLogUnaryInterceptor(logger)
	_, err := interceptor(
		context.Background(),
		struct{}{},
		&grpc.UnaryServerInfo{FullMethod: "/nvke.NodeAgent/NodePreflight"},
		func(context.Context, any) (any, error) { return struct{}{}, nil },
	)
	require.NoError(t, err)

	if !bytes.Equal(fileOutput.Bytes(), serviceOutput.Bytes()) {
		t.Fatalf("audit outputs differ:\nfile: %s\nservice: %s", fileOutput.Bytes(), serviceOutput.Bytes())
	}

	var record map[string]any
	if err := json.Unmarshal(fileOutput.Bytes(), &record); err != nil {
		t.Fatalf("audit output is not JSON: %v", err)
	}
	if got := record["msg"]; got != "grpc request received" {
		t.Errorf("msg = %v, want %q", got, "grpc request received")
	}
	if got := record["method"]; got != "/nvke.NodeAgent/NodePreflight" {
		t.Errorf("method = %v, want %q", got, "/nvke.NodeAgent/NodePreflight")
	}
}

func TestFanoutWriterAttemptsEveryOutput(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("audit file unavailable")
	var serviceOutput bytes.Buffer
	var diagnosticOutput bytes.Buffer
	errorWriter := writerFunc(func([]byte) (int, error) { return 0, wantErr })
	writer := fanoutWriter{
		outputs: []fanoutOutput{
			{name: "file", writer: errorWriter},
			{name: "service", writer: &serviceOutput},
		},
		diagnostics: slog.New(slog.NewJSONHandler(&diagnosticOutput, nil)),
	}
	input := []byte("audit record")

	n, err := writer.Write(input)

	if n != len(input) {
		t.Errorf("Write() count = %d, want %d", n, len(input))
	}
	if !errors.Is(err, wantErr) {
		t.Errorf("Write() error = %v, want an error wrapping %v", err, wantErr)
	}
	if !bytes.Equal(serviceOutput.Bytes(), input) {
		t.Errorf("service output = %q, want %q", serviceOutput.Bytes(), input)
	}

	var diagnostic map[string]any
	require.NoError(t, json.Unmarshal(diagnosticOutput.Bytes(), &diagnostic))
	assert.Equal(t, "failed to write audit output", diagnostic["msg"])
	assert.Equal(t, "file", diagnostic["output"])
	assert.Equal(t, float64(0), diagnostic["output_index"])
	assert.Contains(t, diagnostic["err"], wantErr.Error())
}

func TestFanoutWriterReportsShortWrite(t *testing.T) {
	t.Parallel()

	shortWriter := writerFunc(func([]byte) (int, error) { return 0, nil })
	writer := fanoutWriter{
		outputs: []fanoutOutput{
			{name: "file", writer: io.Discard},
			{name: "service", writer: shortWriter},
		},
		diagnostics: slog.New(slog.DiscardHandler),
	}
	input := []byte("audit record")

	_, err := writer.Write(input)

	if !errors.Is(err, io.ErrShortWrite) {
		t.Errorf("Write() error = %v, want an error wrapping %v", err, io.ErrShortWrite)
	}
}

type synchronizedBuffer struct {
	mu sync.Mutex
	bytes.Buffer
	writes chan struct{}
}

func newSynchronizedBuffer() *synchronizedBuffer {
	return &synchronizedBuffer{writes: make(chan struct{}, 16)}
}

func (b *synchronizedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.Buffer.Write(p)
	b.mu.Unlock()
	b.writes <- struct{}{}
	return n, err
}

func (b *synchronizedBuffer) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Read(p)
}

func (b *synchronizedBuffer) waitForWrite(t *testing.T) {
	t.Helper()
	select {
	case <-b.writes:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for audit record")
	}
}

// The authorizer is the whole of this agent's access control, so these pin what it
// refuses as much as what it admits.
func TestAuthorizeClient(t *testing.T) {
	t.Parallel()

	const agentTrustDomain = "example.org"

	tests := []struct {
		name    string
		id      string
		wantErr bool
	}{
		{name: "renamed tenant path", id: "spiffe://example.org/tenant/nvke/service/cwe/bm/cwe"},
		{name: "renamed service path", id: "spiffe://example.org/nvke-service/cwe"},
		{name: "renamed prefix must end at slash", id: "spiffe://example.org/tenant/nvke/service-evil/cwe", wantErr: true},
		{name: "renamed caller in foreign trust domain", id: "spiffe://attacker.test/tenant/nvke/service/cwe", wantErr: true},
		{name: "legacy service path", id: "spiffe://example.org/nke-service/cloud-workflow-engine"},
		{name: "tenant-grammar path", id: "spiffe://example.org/tenant/nke/service/cloud-workflow-engine/bm/cwe"},
		{name: "tenant-grammar path, other service", id: "spiffe://example.org/tenant/nke/service/capi-manager/bm/cwe"},

		// Different paths that merely share leading characters.
		{name: "legacy prefix is not a substring match", id: "spiffe://example.org/nke-service-evil/cwe", wantErr: true},
		{name: "tenant prefix is not a substring match", id: "spiffe://example.org/tenant/nke/service-evil/cwe", wantErr: true},

		// The tenant segment is inside the prefix, so other tenants are refused.
		{name: "other tenant", id: "spiffe://example.org/tenant/acme/service/cloud-workflow-engine/bm/x", wantErr: true},

		{name: "unrelated path", id: "spiffe://example.org/nke-e2e/probe", wantErr: true},
		{name: "foreign trust domain", id: "spiffe://attacker.test/nke-service/cloud-workflow-engine", wantErr: true},
		{name: "trust domain is not a prefix match", id: "spiffe://example.org.attacker.test/nke-service/cwe", wantErr: true},
	}

	authorize := authorizeClient(agentTrustDomain)

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			id, err := spiffeid.FromString(tc.id)
			if err != nil {
				t.Fatalf("parsing %q: %v", tc.id, err)
			}

			err = authorize(id)
			if tc.wantErr && err == nil {
				t.Fatalf("authorizeClient(%q) = nil, want an error", tc.id)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("authorizeClient(%q) = %v, want nil", tc.id, err)
			}
		})
	}
}

// A misconfigured authentication mode must stop the agent at startup. The
// alternative is a systemd unit that restarts forever while every handshake
// fails, which is what an unrecognized flag already produces.
func TestValidateAuthConfig(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cfg     AgentConfig
		wantErr string
	}{
		{
			name: "default mode needs no exchange configuration",
			cfg:  AgentConfig{GRPCAuthMode: authModeSPIFFEMTLS},
		},
		{
			name: "default mode tolerates disabled mTLS for development",
			cfg:  AgentConfig{GRPCAuthMode: authModeSPIFFEMTLS, DisableMTLS: true},
		},
		{
			name: "tls-jwt with an exchange endpoint",
			cfg: AgentConfig{
				GRPCAuthMode:           authModeTLSJWT,
				DSXIdentityExchangeURL: "https://identity.example.test/v1/exchange",
				DSXIdentityTimeout:     defaultDSXIdentityTimeout,
			},
		},
		{
			name: "tls-jwt cannot run on plaintext gRPC",
			cfg: AgentConfig{
				GRPCAuthMode:           authModeTLSJWT,
				DisableMTLS:            true,
				DSXIdentityExchangeURL: "https://identity.example.test/v1/exchange",
			},
			wantErr: "cannot be combined with --disable-mtls",
		},
		{
			name:    "tls-jwt without an exchange endpoint",
			cfg:     AgentConfig{GRPCAuthMode: authModeTLSJWT},
			wantErr: "requires --dsx-identity-exchange-url or --dsx-identity-metadata-url",
		},
		{
			name: "tls-jwt with a metadata service",
			cfg: AgentConfig{
				GRPCAuthMode:             authModeTLSJWT,
				DSXIdentityMetadataURL:   "http://169.254.169.254",
				ControllerClientCABundle: "/etc/nvke/controller-ca.crt",
			},
		},
		{
			name: "tls-jwt with both token sources",
			cfg: AgentConfig{
				GRPCAuthMode:           authModeTLSJWT,
				DSXIdentityExchangeURL: "https://identity.example.test/v1/exchange",
				DSXIdentityMetadataURL: "http://169.254.169.254",
			},
			wantErr: "mutually exclusive",
		},
		{
			name: "metadata service without external mTLS",
			cfg: AgentConfig{
				GRPCAuthMode:           authModeTLSJWT,
				DSXIdentityMetadataURL: "http://169.254.169.254",
			},
			wantErr: "--dsx-identity-metadata-url requires --nvke-controller-client-ca-bundle",
		},
		{
			name: "metadata service without tls-jwt",
			cfg: AgentConfig{
				GRPCAuthMode:           authModeSPIFFEMTLS,
				DSXIdentityMetadataURL: "http://169.254.169.254",
			},
			wantErr: "--dsx-identity-metadata-url requires --grpc-auth-mode=tls-jwt",
		},
		{
			name:    "unknown mode",
			cfg:     AgentConfig{GRPCAuthMode: "mtls"},
			wantErr: `--grpc-auth-mode must be "spiffe-mtls" or "tls-jwt", got "mtls"`,
		},
		{
			name:    "empty mode",
			cfg:     AgentConfig{},
			wantErr: `got ""`,
		},
		{
			name: "external mTLS alongside tls-jwt",
			cfg: AgentConfig{
				GRPCAuthMode:             authModeTLSJWT,
				DSXIdentityExchangeURL:   "https://identity.example.test/v1/exchange",
				DSXIdentityTimeout:       defaultDSXIdentityTimeout,
				ControllerClientCABundle: "/etc/nke/controller-ca.crt",
			},
		},
		{
			// The controller does not verify the certificate the agent serves
			// in this mode, so the identity token is the only thing that
			// authenticates the agent.
			name: "external mTLS without tls-jwt",
			cfg: AgentConfig{
				GRPCAuthMode:             authModeSPIFFEMTLS,
				ControllerClientCABundle: "/etc/nke/controller-ca.crt",
			},
			wantErr: "--nvke-controller-client-ca-bundle requires --grpc-auth-mode=tls-jwt",
		},
		{
			name: "external mTLS cannot run on plaintext gRPC",
			cfg: AgentConfig{
				GRPCAuthMode:             authModeTLSJWT,
				DisableMTLS:              true,
				DSXIdentityExchangeURL:   "https://identity.example.test/v1/exchange",
				ControllerClientCABundle: "/etc/nke/controller-ca.crt",
			},
			wantErr: "--nvke-controller-client-ca-bundle cannot be combined with --disable-mtls",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := validateAuthConfig(tc.cfg)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validateAuthConfig() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("validateAuthConfig() = nil, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("validateAuthConfig() = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestNewVaultJWTFetcher(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cfg     AgentConfig
		wantErr string
	}{
		{
			name: "SPIRE's JWT-SVID when no DSX Identity is configured",
			cfg:  AgentConfig{GRPCAuthMode: authModeSPIFFEMTLS},
		},
		{
			name: "exchanged through DSX Identity",
			cfg: AgentConfig{
				GRPCAuthMode:           authModeTLSJWT,
				DSXIdentityExchangeURL: "https://identity.example.test/v1/exchange",
				DSXIdentityTimeout:     time.Second,
			},
		},
		{
			name: "none from the DSX metadata service: that identity has no cluster in it",
			cfg: AgentConfig{
				GRPCAuthMode:           authModeTLSJWT,
				DSXIdentityMetadataURL: "http://169.254.169.254",
				DSXIdentityTimeout:     time.Second,
			},
			wantErr: "not supported yet on a node whose agent takes its token from the DSX metadata service",
		},
		{
			name: "an unusable exchange endpoint",
			cfg: AgentConfig{
				GRPCAuthMode:           authModeTLSJWT,
				DSXIdentityExchangeURL: "http://identity.example.test",
				DSXIdentityTimeout:     time.Second,
			},
			wantErr: "creating dsx identity exchange client",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			fetch, err := newVaultJWTFetcher(tt.cfg)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.NotNil(t, fetch)
		})
	}
}

func TestControllerAudienceCompatibility(t *testing.T) {
	for _, audience := range []string{"", "nke-controller", "nvke-controller"} {
		if err := validateAuthConfig(AgentConfig{ControllerAudience: audience, GRPCAuthMode: authModeSPIFFEMTLS}); err != nil {
			t.Errorf("audience %q: %v", audience, err)
		}
	}
	if err := validateAuthConfig(AgentConfig{ControllerAudience: "other-service", GRPCAuthMode: authModeSPIFFEMTLS}); err == nil {
		t.Fatal("unsupported audience accepted")
	}
}

func TestControllerClientCABundleName(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		args    []string
		want    string
		wantErr string
	}{
		{name: "unset", want: ""},
		{name: "flag", args: []string{"--nvke-controller-client-ca-bundle=/nvke.crt"}, want: "/nvke.crt"},
		{name: "env", env: map[string]string{"NVKE_CONTROLLER_CLIENT_CA_BUNDLE": "/nvke.crt"}, want: "/nvke.crt"},
		{
			name: "flag overrides env",
			env:  map[string]string{"NVKE_CONTROLLER_CLIENT_CA_BUNDLE": "/env.crt"},
			args: []string{"--nvke-controller-client-ca-bundle=/flag.crt"},
			want: "/flag.crt",
		},
		{
			name: "empty flag overrides env",
			env:  map[string]string{"NVKE_CONTROLLER_CLIENT_CA_BUNDLE": "/env.crt", "NKE_CONTROLLER_CLIENT_CA_BUNDLE": "/other.crt"},
			args: []string{"--nvke-controller-client-ca-bundle="},
			want: "",
		},
		{
			name:    "--controller-client-ca-bundle is not a flag",
			args:    []string{"--controller-client-ca-bundle=/other.crt"},
			wantErr: "flag provided but not defined: -controller-client-ca-bundle",
		},
		{
			// An unread setting leaves external mTLS off, so the agent stays on SPIFFE mTLS.
			name: "NKE_CONTROLLER_CLIENT_CA_BUNDLE is not read",
			env:  map[string]string{"NKE_CONTROLLER_CLIENT_CA_BUNDLE": "/other.crt"},
			want: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NVKE_CONTROLLER_CLIENT_CA_BUNDLE", "")
			t.Setenv("NKE_CONTROLLER_CLIENT_CA_BUNDLE", "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			fs := flag.NewFlagSet("agent", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			bundle := registerControllerClientCABundleFlag(fs)
			err := fs.Parse(tc.args)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Parse(%v) = %v, want error containing %q", tc.args, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Parse(%v) = %v", tc.args, err)
			}
			if got := *bundle; got != tc.want {
				t.Fatalf("controller client CA bundle = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestControlPlaneEndpointGateFlags(t *testing.T) {
	const (
		file     = "--control-plane-endpoint-gate-file=/var/lib/nvke/gate"
		iface    = "--control-plane-endpoint-backend-interface=eth0"
		settle   = "--control-plane-endpoint-gate-settle="
		unitText = "--control-plane-endpoint-gate-file /var/lib/nvke/control-plane-endpoint.gate " +
			"--control-plane-endpoint-backend-interface eth0 --control-plane-endpoint-gate-settle 10s"
	)
	gate := func(file, backendInterface string, settle time.Duration) server.ControlPlaneEndpointGate {
		return server.ControlPlaneEndpointGate{File: file, BackendInterface: backendInterface, Settle: settle}
	}
	// A folder that exists, as the folder of the gate file does on a node.
	existingDir := t.TempDir()
	absentFile := filepath.Join(existingDir, "control-plane-endpoint.gate")

	tests := []struct {
		name    string
		args    []string
		want    server.ControlPlaneEndpointGate
		wantErr string
	}{
		// The form the flags take in AGENT_ARGS, with a space before each value.
		{name: "gate file, backend interface and settle time", args: strings.Fields(unitText), want: gate("/var/lib/nvke/control-plane-endpoint.gate", "eth0", 10*time.Second)},
		{name: "no gate flag means no gate", want: gate("", "", 10*time.Second)},
		{name: "a settle time alone means no gate", args: []string{settle + "30s"}, want: gate("", "", 30*time.Second)},
		{name: "the settle time defaults to 10 seconds", args: []string{file, iface}, want: gate("/var/lib/nvke/gate", "eth0", 10*time.Second)},
		{name: "a settle time of zero closes the sockets at once", args: []string{file, iface, settle + "0"}, want: gate("/var/lib/nvke/gate", "eth0", 0)},
		{name: "a gate file needs a backend interface", args: []string{file}, wantErr: "--control-plane-endpoint-gate-file requires --control-plane-endpoint-backend-interface"},
		{name: "a backend interface needs a gate file", args: []string{iface}, wantErr: "--control-plane-endpoint-backend-interface requires --control-plane-endpoint-gate-file"},
		{
			name:    "a gate file must be an absolute path",
			args:    []string{"--control-plane-endpoint-gate-file=gate", iface},
			wantErr: `--control-plane-endpoint-gate-file must be an absolute path, got "gate"`,
		},
		{name: "a settle time must not be negative", args: []string{file, iface, settle + "-1s"}, wantErr: "--control-plane-endpoint-gate-settle must not be negative"},
		{
			name:    "a gate file must not be an existing directory",
			args:    []string{"--control-plane-endpoint-gate-file=" + existingDir, iface},
			wantErr: `--control-plane-endpoint-gate-file must not be a directory, got "` + existingDir + `"`,
		},
		// A path of this form names a directory also when nothing exists there.
		{
			name:    "a gate file must not end with a separator",
			args:    []string{"--control-plane-endpoint-gate-file=" + absentFile + "/", iface},
			wantErr: `--control-plane-endpoint-gate-file must not be a directory, got "` + absentFile + `/"`,
		},
		{
			name:    "a gate file must not end with a dot element",
			args:    []string{"--control-plane-endpoint-gate-file=" + absentFile + "/.", iface},
			wantErr: `--control-plane-endpoint-gate-file must not be a directory, got "` + absentFile + `/."`,
		},
		{
			name:    "a gate file must not end with a parent element",
			args:    []string{"--control-plane-endpoint-gate-file=" + absentFile + "/..", iface},
			wantErr: `--control-plane-endpoint-gate-file must not be a directory, got "` + absentFile + `/.."`,
		},
		// No file is the open gate, so the file is absent on each normal start.
		{
			name: "a gate file that does not exist yet in an existing directory is accepted",
			args: []string{"--control-plane-endpoint-gate-file=" + absentFile, iface},
			want: gate(absentFile, "eth0", 10*time.Second),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("agent", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			read := registerControlPlaneEndpointGateFlags(fs)
			require.NoError(t, fs.Parse(tc.args))

			err := validateEndpointGateConfig(read())

			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, read())
		})
	}
}

func TestAuditLogCarriesIncomingTraceContext(t *testing.T) {
	auditLog := newSynchronizedBuffer()
	server := grpc.NewServer(newGRPCServerOptions(slog.New(slog.NewJSONHandler(auditLog, nil)))...)
	healthpb.RegisterHealthServer(server, health.NewServer())

	listener := bufconn.Listen(1024 * 1024)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		_ = listener.Close()
	})

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	client := healthpb.NewHealthClient(conn)

	const traceID = "0123456789abcdef0123456789abcdef"
	const parentSpanID = "0123456789abcdef"
	tracedCtx := metadata.AppendToOutgoingContext(
		context.Background(),
		"traceparent", "00-"+traceID+"-"+parentSpanID+"-01",
	)
	_, err = client.Check(tracedCtx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	_, err = client.Check(context.Background(), &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	malformedCtx := metadata.AppendToOutgoingContext(
		context.Background(),
		"traceparent", "not-a-valid-traceparent",
	)
	_, err = client.Check(malformedCtx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)

	decoder := json.NewDecoder(auditLog)
	var tracedRecord map[string]any
	auditLog.waitForWrite(t)
	require.NoError(t, decoder.Decode(&tracedRecord))
	assert.Equal(t, traceID, tracedRecord["trace_id"])
	assert.Equal(t, parentSpanID, tracedRecord["span_id"])
	assert.Equal(t, "/grpc.health.v1.Health/Check", tracedRecord["method"])
	assert.GreaterOrEqual(t, tracedRecord["duration_ms"], float64(0))

	var untracedRecord map[string]any
	auditLog.waitForWrite(t)
	require.NoError(t, decoder.Decode(&untracedRecord))
	assert.NotContains(t, untracedRecord, "trace_id")
	assert.NotContains(t, untracedRecord, "span_id")

	var malformedRecord map[string]any
	auditLog.waitForWrite(t)
	require.NoError(t, decoder.Decode(&malformedRecord))
	assert.NotContains(t, malformedRecord, "trace_id")
	assert.NotContains(t, malformedRecord, "span_id")

	tracedStreamCtx, cancelTracedStream := context.WithCancel(tracedCtx)
	tracedStream, err := client.Watch(tracedStreamCtx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	_, err = tracedStream.Recv()
	require.NoError(t, err)
	cancelTracedStream()
	_, err = tracedStream.Recv()
	require.Error(t, err)

	var tracedStreamRecord map[string]any
	auditLog.waitForWrite(t)
	require.NoError(t, decoder.Decode(&tracedStreamRecord))
	assert.Equal(t, traceID, tracedStreamRecord["trace_id"])
	assert.Equal(t, parentSpanID, tracedStreamRecord["span_id"])
	assert.Equal(t, "/grpc.health.v1.Health/Watch", tracedStreamRecord["method"])
	assert.GreaterOrEqual(t, tracedStreamRecord["duration_ms"], float64(0))

	untracedStreamCtx, cancelUntracedStream := context.WithCancel(context.Background())
	untracedStream, err := client.Watch(untracedStreamCtx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	_, err = untracedStream.Recv()
	require.NoError(t, err)
	cancelUntracedStream()
	_, err = untracedStream.Recv()
	require.Error(t, err)

	var untracedStreamRecord map[string]any
	auditLog.waitForWrite(t)
	require.NoError(t, decoder.Decode(&untracedStreamRecord))
	assert.NotContains(t, untracedStreamRecord, "trace_id")
	assert.NotContains(t, untracedStreamRecord, "span_id")
	assert.Equal(t, "/grpc.health.v1.Health/Watch", untracedStreamRecord["method"])
}

// The controller rewrites AGENT_ARGS on a running node, so a list this binary
// cannot parse has to be rejected while the node is still reachable rather than
// at the restart that applies it.
func TestValidateAgentArgs(t *testing.T) {
	// The cases that must pass name their own audit log, so the result does not
	// depend on /var/log being writable where the tests run.
	auditLog := "--audit-log-file=" + filepath.Join(t.TempDir(), "audit.log")
	tests := map[string]struct {
		args    []string
		wantErr bool
	}{
		"the arguments a provisioned node runs with": {
			args: []string{auditLog, "--secure-server-port", "15005", "--controller-audience=nvke-controller"},
		},
		"an unknown flag": {
			args:    []string{"--secure-server-port", "15005", "--not-a-flag"},
			wantErr: true,
		},
		"a value the flag's type rejects": {
			args:    []string{"--dsx-identity-timeout=soon"},
			wantErr: true,
		},
		"a positional argument the agent would ignore": {
			args:    []string{"--disable-mtls", "init"},
			wantErr: true,
		},
		"--version, which prints and exits instead of serving": {
			args:    []string{"--version"},
			wantErr: true,
		},
		"an auth combination the startup check rejects": {
			args:    []string{"--disable-mtls", "--grpc-auth-mode=tls-jwt"},
			wantErr: true,
		},
		"an unknown gRPC auth mode": {
			args:    []string{"--grpc-auth-mode=none"},
			wantErr: true,
		},
		"an audience the startup check rejects": {
			args:    []string{"--controller-audience=someone-else"},
			wantErr: true,
		},
		"a plaintext identity exchange endpoint the client rejects": {
			args:    []string{"--grpc-auth-mode=tls-jwt", "--dsx-identity-exchange-url=http://identity.example"},
			wantErr: true,
		},
		"an identity exchange timeout the client rejects": {
			args: []string{
				"--grpc-auth-mode=tls-jwt",
				"--dsx-identity-exchange-url=https://identity.example",
				"--dsx-identity-timeout=0s",
			},
			wantErr: true,
		},
		"an https identity exchange endpoint": {
			args: []string{auditLog, "--grpc-auth-mode=tls-jwt", "--dsx-identity-exchange-url=https://identity.example"},
		},
		"a listener port outside the valid range": {
			args:    []string{"--secure-server-port=65536"},
			wantErr: true,
		},
		"a listener port that is not a number": {
			args:    []string{"--secure-server-port=grpc"},
			wantErr: true,
		},
		"port 0, which binds an arbitrary port the controller cannot find": {
			args:    []string{"--secure-server-port=0"},
			wantErr: true,
		},
		"an audit-log path in a directory that does not exist": {
			args:    []string{"--audit-log-file=/no-such-directory/audit.log"},
			wantErr: true,
		},
		"an audit-log path that is a directory": {
			args:    []string{"--audit-log-file=" + os.TempDir()},
			wantErr: true,
		},
		"an audit-log path that is not a regular file": {
			args:    []string{"--audit-log-file=/dev/null"},
			wantErr: true,
		},
		"an identity CA bundle that does not exist": {
			args: []string{
				"--grpc-auth-mode=tls-jwt",
				"--dsx-identity-exchange-url=https://identity.example",
				"--dsx-identity-ca-bundle=/no-such-directory/ca.crt",
			},
			wantErr: true,
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			err := validateAgentArgs(params.args)
			if params.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// A candidate audit-log path has to be checked without side effects: the
// argument list may still be rejected for another reason, and main treats an
// unopenable audit log as fatal.
func TestValidateAuditLogPath(t *testing.T) {
	t.Run("creates no file while probing a path that does not exist yet", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "audit.log")
		require.NoError(t, validateAuditLogPath(path))
		_, err := os.Stat(path)
		assert.True(t, os.IsNotExist(err), "the probe left a file behind at %s", path)
	})

	t.Run("keeps a file that already exists", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "audit.log")
		require.NoError(t, os.WriteFile(path, []byte("existing\n"), 0o644))
		require.NoError(t, validateAuditLogPath(path))
		contents, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, "existing\n", string(contents))
	})

	t.Run("rejects a FIFO, which would block the open forever", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "audit.fifo")
		require.NoError(t, syscall.Mkfifo(path, 0o644))
		require.Error(t, validateAuditLogPath(path))
	})

	t.Run("rejects a path it could not create", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores the directory permissions this case relies on")
		}
		dir := t.TempDir()
		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		require.Error(t, validateAuditLogPath(filepath.Join(dir, "audit.log")))
	})

	t.Run("rejects an empty path", func(t *testing.T) {
		require.Error(t, validateAuditLogPath(""))
	})
}
