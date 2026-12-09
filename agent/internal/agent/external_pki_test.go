// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsx-ai-factory/nvke/agent/internal/castore"
	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
	nvkeutils "github.com/dsx-ai-factory/nvke/agent/pkg/utils"
)

const externalPKICluster = "4f6c1c1e-0000-4000-8000-000000000001"

func validExternalPKI() *pb.ExternalPKI {
	return &pb.ExternalPKI{
		VaultAddress:   "https://127.0.0.1:1",
		VaultNamespace: "nvke",
		JwtAuthMount:   "nvke-jwt",
		JwtRole:        "nvke-cluster-" + externalPKICluster,
		JwtAudience:    "nvke:pki:agent",
		PkiMount:       "nvke-pki",
		RootIssuerId:   "nvke-root",
		RootCertSha384: strings.Repeat("ab", 48),
		ClusterUuid:    externalPKICluster,
		CaTtlSeconds:   3600,
	}
}

func vaultJWT(context.Context, string) (string, error) { return "agent.jwt", nil }

// TestExecuteKubeadmInitRefusesExternalPKIThatCannotSucceed checks that the agent fails closed up front: it refuses
// the request and never runs kubeadm, so the cluster's CAs are never self-signed in its place.
func TestExecuteKubeadmInitRefusesExternalPKIThatCannotSucceed(t *testing.T) {
	tests := []struct {
		name     string
		opt      *pb.ExternalPKI
		files    []*pb.File
		vaultJWT func(context.Context, string) (string, error)
		wantCode codes.Code
		wantErr  string
	}{
		{
			name:     "invalid option",
			opt:      &pb.ExternalPKI{ClusterUuid: externalPKICluster},
			vaultJWT: vaultJWT,
			wantCode: codes.InvalidArgument,
			wantErr:  "invalid external PKI option",
		},
		{
			name:     "a request file replaces a CA",
			opt:      validExternalPKI(),
			files:    []*pb.File{{Path: "/etc/kubernetes/pki/ca.crt", Content: []byte("cert")}},
			vaultJWT: vaultJWT,
			wantCode: codes.InvalidArgument,
			wantErr:  "also writes /etc/kubernetes/pki/ca.crt",
		},
		{
			name:     "a request file inside the CA store",
			opt:      validExternalPKI(),
			files:    []*pb.File{{Path: "/etc/kubernetes/pki/../pki/etcd/ca.key", Content: []byte("key")}},
			vaultJWT: vaultJWT,
			wantCode: codes.InvalidArgument,
			wantErr:  "also writes /etc/kubernetes/pki/etcd/ca.key",
		},
		{
			name:     "no Vault JWT source",
			opt:      validExternalPKI(),
			wantCode: codes.FailedPrecondition,
			wantErr:  "this agent has none configured",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner := &MockRunner{Output: []byte(initOutput)}
			server := &NodeAgentServer{
				Runner:     runner,
				FileWriter: &MockFileWriter{},
				Persister:  &MockPersister{},
				NodeStatus: &NodeStatus{Status: NotReadyStatus},
				VaultJWT:   tt.vaultJWT,
			}

			_, err := server.ExecuteKubeadmInit(context.Background(), &pb.KubeadmInitRequest{
				PodNetworkCidr:       "10.244.0.0/16",
				ControlPlaneEndpoint: "192.168.0.1:6443",
				NoCniInstall:         true,
				ExternalPki:          tt.opt,
				Files:                tt.files,
			})

			require.Error(t, err, "a gRPC error, because the controller drops a response's ErrorStatus")
			assert.Equal(t, tt.wantCode, status.Code(err))
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, 0, runner.RunCalls)
			assert.Equal(t, NotReadyStatus, server.NodeStatus.Status)
		})
	}
}

func TestProcessKubeadmInitStopsWhenExternalPKIFails(t *testing.T) {
	runner := &MockRunner{Output: []byte(initOutput)}
	server := newKubeadmFileTestServer(t)
	server.Runner = runner
	server.NodeStatus = &NodeStatus{Status: PendingStatus, Phase: InitPhase, Role: ControlPlaneRole}
	server.VaultJWT = vaultJWT
	vault := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
	}))
	t.Cleanup(vault.Close)
	opt := validExternalPKI()
	opt.VaultAddress = vault.URL
	opt.VaultCaPem = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: vault.Certificate().Raw}))

	server.processKubeadmInit([]string{"init", "--upload-certs"}, &pb.KubeadmInitRequest{NoCniInstall: true, ExternalPki: opt})

	assert.Equal(t, ErrorStatus, server.NodeStatus.Status)
	assert.Contains(t, server.NodeStatus.CurrentMessage, "external PKI failed")
	assert.Contains(t, server.NodeStatus.CurrentMessage, "http 403")
	assert.Equal(t, 0, runner.RunCalls, "kubeadm must not run: it would self-sign the CAs")
	_, err := os.Stat(filepath.Join(server.RootPath, kubeadmPKIDir, "ca.crt"))
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestProcessKubeadmInitRunsKubeadmWithTheStoredCAs(t *testing.T) {
	server := newKubeadmFileTestServer(t)
	server.NodeStatus = &NodeStatus{Status: PendingStatus, Phase: InitPhase, Role: ControlPlaneRole}
	server.VaultJWT = func(context.Context, string) (string, error) { return "", errors.New("vault must not be asked") }
	pki := filepath.Join(server.RootPath, kubeadmPKIDir)
	store, err := castore.Open(pki, externalPKICluster)
	require.NoError(t, err)
	for _, name := range []string{castore.KubernetesCA, castore.EtcdCA, castore.FrontProxyCA} {
		require.NoError(t, store.WriteKey(name, []byte("key")))
		require.NoError(t, store.WriteCert(name, []byte("cert")))
	}
	server.Runner = &MockRunner{Runners: []runner{
		runForCommand("kubeadm", []string{"init", "--upload-certs"}, func(string, []string, *nvkeutils.CommandOptions) ([]byte, error) {
			_, err := os.Stat(filepath.Join(pki, "etcd", "ca.crt"))
			require.NoError(t, err, "the CAs are in place before kubeadm runs")
			return []byte(initOutput), nil
		}),
	}}

	server.processKubeadmInit([]string{"init", "--upload-certs"}, &pb.KubeadmInitRequest{NoCniInstall: true, ExternalPki: validExternalPKI()})

	assert.Equal(t, ReadyStatus, server.NodeStatus.Status)
	assert.Equal(t, "init succeeded", server.NodeStatus.KubeadmStatus)
}
