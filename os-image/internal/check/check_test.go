// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package check

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/test/bufconn"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

func TestNormalizeEndpoint(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr string
	}{
		{name: "host and port", in: "192.0.2.10:15005", want: "192.0.2.10:15005"},
		{name: "host only uses default port", in: "192.0.2.10", want: "192.0.2.10:15005"},
		{name: "empty", in: "  ", wantErr: "endpoint is required"},
		{name: "ipv6 with port", in: "[2001:db8::1]:15005", want: "[2001:db8::1]:15005"},
		{name: "bare ipv6 rejected", in: "2001:db8::1", wantErr: "IPv6"},
		{name: "bracketed ipv6 uses default port", in: "[2001:db8::1]", want: "[2001:db8::1]:15005"},
		{name: "port without host", in: ":15005", wantErr: "host is required"},
		{name: "host with empty port", in: "host:", wantErr: "port must be 1-65535"},
		{name: "lone open bracket", in: "[", wantErr: "host is required"},
		{name: "unclosed ipv6 bracket", in: "[::1", wantErr: "IPv6"},
		{name: "empty brackets", in: "[]", wantErr: "host is required"},
		{name: "bracketed ipv6 with empty port", in: "[::1]:", wantErr: "port must be 1-65535"},
		{name: "port zero", in: "host:0", wantErr: "port must be 1-65535"},
		{name: "port out of range", in: "host:99999", wantErr: "port must be 1-65535"},
		{name: "stray close bracket", in: "a]", wantErr: "host is required"},
		{name: "space inside brackets is trimmed", in: "[ a ]:80", want: "a:80"},
		{name: "blank host inside brackets", in: "[ ]", wantErr: "host is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := NormalizeEndpoint(tc.in)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("NormalizeEndpoint(%q) error = nil, want %q", tc.in, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("NormalizeEndpoint(%q) error = %v, want substring %q", tc.in, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("NormalizeEndpoint(%q) unexpected error: %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("NormalizeEndpoint(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestHasNodeAgent(t *testing.T) {
	t.Parallel()
	if HasNodeAgent(nil) {
		t.Fatal("HasNodeAgent(nil) = true")
	}
	if HasNodeAgent([]string{"grpc.reflection.v1.ServerReflection"}) {
		t.Fatal("HasNodeAgent(reflection-only) = true")
	}
	if !HasNodeAgent([]string{"grpc.reflection.v1.ServerReflection", NodeAgentService}) {
		t.Fatal("HasNodeAgent(with NodeAgent) = false")
	}
}

type stubAgent struct {
	nvkeproto.UnimplementedNodeAgentServer
}

func (s *stubAgent) GetKubeadmStatus(
	_ context.Context,
	_ *nvkeproto.KubeadmStatusRequest,
) (*nvkeproto.KubeadmStatusResponse, error) {
	return &nvkeproto.KubeadmStatusResponse{
		KubeadmStatus: "pending",
		AgentVersion:  "test",
	}, nil
}

func TestListServicesAndStatus(t *testing.T) {
	t.Parallel()

	lis := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	nvkeproto.RegisterNodeAgentServer(server, &stubAgent{})
	reflection.Register(server)
	go func() {
		_ = server.Serve(lis)
	}()
	t.Cleanup(server.Stop)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	conn, err := grpc.NewClient(
		"passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
			return lis.Dial()
		}),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("grpc.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	services, err := ListServices(ctx, conn)
	if err != nil {
		t.Fatalf("ListServices: %v", err)
	}
	if !HasNodeAgent(services) {
		t.Fatalf("HasNodeAgent(%v) = false", services)
	}

	statusResp, err := nvkeproto.NewNodeAgentClient(conn).GetKubeadmStatus(ctx, &nvkeproto.KubeadmStatusRequest{})
	if err != nil {
		t.Fatalf("GetKubeadmStatus: %v", err)
	}
	if statusResp.GetKubeadmStatus() != "pending" {
		t.Fatalf("kubeadm status = %q, want pending", statusResp.GetKubeadmStatus())
	}
	if statusResp.GetAgentVersion() != "test" {
		t.Fatalf("agent version = %q, want test", statusResp.GetAgentVersion())
	}
}

func TestAuthorizedClientPath(t *testing.T) {
	for _, path := range []string{"/tenant/nvke/service/cwe", "/nvke-service/cwe", "/tenant/nke/service/cwe", "/nke-service/cwe"} {
		if !authorizedClientPath(path) {
			t.Errorf("authorizedClientPath(%q) = false", path)
		}
	}
	for _, path := range []string{"/tenant/nvke/service-evil/cwe", "/nvke-service-evil/cwe", "/tenant/other/service/cwe"} {
		if authorizedClientPath(path) {
			t.Errorf("authorizedClientPath(%q) = true", path)
		}
	}
}
