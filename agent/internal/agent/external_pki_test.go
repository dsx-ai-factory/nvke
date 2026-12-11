// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsx-ai-factory/nvke/agent/internal/castore"
	"github.com/dsx-ai-factory/nvke/agent/internal/clusterpki"
	"github.com/dsx-ai-factory/nvke/agent/internal/externalpki"
	"github.com/dsx-ai-factory/nvke/agent/internal/vaultjwt"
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

// vaultJWTSource returns a VaultJWTSource that builds fetch, or fails with err.
func vaultJWTSource(fetch vaultjwt.FetchFunc, err error) func() (vaultjwt.FetchFunc, error) {
	return func() (vaultjwt.FetchFunc, error) { return fetch, err }
}

// TestExecuteKubeadmInitRefusesExternalPKIThatCannotSucceed checks that the agent fails closed up front: it refuses
// the request and never runs kubeadm, so the cluster's CAs are never self-signed in its place.
func TestExecuteKubeadmInitRefusesExternalPKIThatCannotSucceed(t *testing.T) {
	tests := []struct {
		name      string
		opt       *pb.ExternalPKI
		files     []*pb.File
		config    string
		args      []string
		vaultJWT  vaultjwt.FetchFunc
		sourceErr error
		wantCode  codes.Code
		wantErr   string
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
			name:     "the init config moves the certificates directory",
			opt:      validExternalPKI(),
			config:   "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n---\nkind: ClusterConfiguration\ncertificatesDir: /srv/pki\n",
			vaultJWT: vaultJWT,
			wantCode: codes.InvalidArgument,
			wantErr:  `certificatesDir "/srv/pki"`,
		},
		{
			name:     "--cert-dir moves it",
			opt:      validExternalPKI(),
			args:     []string{"--cert-dir=/srv/pki"},
			vaultJWT: vaultJWT,
			wantCode: codes.InvalidArgument,
			wantErr:  `--cert-dir "/srv/pki"`,
		},
		{
			name:     "--cert-dir moves it, as two arguments",
			opt:      validExternalPKI(),
			args:     []string{"--cert-dir", "/srv/pki"},
			vaultJWT: vaultJWT,
			wantCode: codes.InvalidArgument,
			wantErr:  `--cert-dir "/srv/pki"`,
		},
		{
			name:     "--rootfs chroots kubeadm",
			opt:      validExternalPKI(),
			args:     []string{"--rootfs=/srv/node"},
			vaultJWT: vaultJWT,
			wantCode: codes.InvalidArgument,
			wantErr:  `--rootfs "/srv/node"`,
		},
		{
			name:     "--rootfs chroots kubeadm, as two arguments",
			opt:      validExternalPKI(),
			args:     []string{"--rootfs", "/srv/node"},
			vaultJWT: vaultJWT,
			wantCode: codes.InvalidArgument,
			wantErr:  `--rootfs "/srv/node"`,
		},
		{
			name:     "no Vault JWT source",
			opt:      validExternalPKI(),
			wantCode: codes.FailedPrecondition,
			wantErr:  "this agent has none configured",
		},
		{
			name:      "no Vault JWT source, with the reason",
			opt:       validExternalPKI(),
			sourceErr: errors.New("the token comes from the DSX metadata service"),
			wantCode:  codes.FailedPrecondition,
			wantErr:   "needs a Vault JWT source: the token comes from the DSX metadata service",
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
			}
			if tt.vaultJWT != nil || tt.sourceErr != nil {
				server.VaultJWTSource = vaultJWTSource(tt.vaultJWT, tt.sourceErr)
			}

			_, err := server.ExecuteKubeadmInit(context.Background(), &pb.KubeadmInitRequest{
				PodNetworkCidr:       "10.244.0.0/16",
				ControlPlaneEndpoint: "192.168.0.1:6443",
				NoCniInstall:         true,
				ExternalPki:          tt.opt,
				Files:                tt.files,
				InitConfig:           tt.config,
				ExtraArgs:            tt.args,
			})

			require.Error(t, err, "a gRPC error, because the controller drops a response's ErrorStatus")
			assert.Equal(t, tt.wantCode, status.Code(err))
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Equal(t, 0, runner.RunCalls)
			assert.Equal(t, NotReadyStatus, server.NodeStatus.Status)
		})
	}
}

func TestCheckCertificatesDirAcceptsTheDefault(t *testing.T) {
	for name, req := range map[string]*pb.KubeadmInitRequest{
		"nothing set":            {},
		"the default, by flag":   {ExtraArgs: []string{"--cert-dir=/etc/kubernetes/pki/"}},
		"the default, in config": {InitConfig: "kind: ClusterConfiguration\ncertificatesDir: /etc/kubernetes/pki\n"},
		"another kind's field":   {InitConfig: "kind: InitConfiguration\ncertificatesDir: /srv/pki\n"},
		"the root, by flag":      {ExtraArgs: []string{"--rootfs=/"}},
		"arguments the config replaces": {
			InitConfig: "kind: ClusterConfiguration\n",
			ExtraArgs:  []string{"--cert-dir=/srv/pki", "--rootfs=/srv/node"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.NoError(t, checkCertificatesDir(req))
		})
	}
}

func TestProcessKubeadmInitStopsWhenExternalPKIFails(t *testing.T) {
	runner := &MockRunner{Output: []byte(initOutput)}
	server := newKubeadmFileTestServer(t)
	server.Runner = runner
	server.NodeStatus = &NodeStatus{Status: PendingStatus, Phase: InitPhase, Role: ControlPlaneRole}
	server.VaultJWTSource = vaultJWTSource(vaultJWT, nil)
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

func TestProcessKubeadmInitStopsWhenTheVaultJWTSourceFails(t *testing.T) {
	runner := &MockRunner{Output: []byte(initOutput)}
	server := newKubeadmFileTestServer(t)
	server.Runner = runner
	server.NodeStatus = &NodeStatus{Status: PendingStatus, Phase: InitPhase, Role: ControlPlaneRole}
	server.VaultJWTSource = vaultJWTSource(nil, errors.New("unreadable dsx identity ca bundle"))

	server.processKubeadmInit([]string{"init", "--upload-certs"}, &pb.KubeadmInitRequest{NoCniInstall: true, ExternalPki: validExternalPKI()})

	assert.Equal(t, ErrorStatus, server.NodeStatus.Status)
	assert.Contains(t, server.NodeStatus.CurrentMessage, "no Vault JWT source: unreadable dsx identity ca bundle")
	assert.Equal(t, 0, runner.RunCalls, "kubeadm must not run: it would self-sign the CAs")
}

func TestProcessKubeadmInitRunsKubeadmWithTheStoredCAs(t *testing.T) {
	server := newKubeadmFileTestServer(t)
	server.NodeStatus = &NodeStatus{Status: PendingStatus, Phase: InitPhase, Role: ControlPlaneRole}
	server.VaultJWTSource = vaultJWTSource(func(context.Context, string) (string, error) {
		return "", errors.New("vault must not be asked")
	}, nil)
	pki := filepath.Join(server.RootPath, kubeadmPKIDir)
	opt := validExternalPKI()
	opt.RootCertSha384 = storeSignedCAs(t, pki)
	server.Runner = &MockRunner{Runners: []runner{
		runForCommand("kubeadm", []string{"init", "--upload-certs"}, func(string, []string, *nvkeutils.CommandOptions) ([]byte, error) {
			_, err := os.Stat(filepath.Join(pki, "etcd", "ca.crt"))
			require.NoError(t, err, "the CAs are in place before kubeadm runs")
			return []byte(initOutput), nil
		}),
	}}

	server.processKubeadmInit([]string{"init", "--upload-certs"}, &pb.KubeadmInitRequest{NoCniInstall: true, ExternalPki: opt})

	assert.Equal(t, ReadyStatus, server.NodeStatus.Status)
	assert.Equal(t, "init succeeded", server.NodeStatus.KubeadmStatus)
}

// storeSignedCAs stores the cluster's three CAs, as an earlier run would have, under a new root, and returns the
// root's SHA-384 pin.
func storeSignedCAs(t *testing.T, pki string) string {
	t.Helper()
	rootKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	rootTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "NVKE root"}, IsCA: true, BasicConstraintsValid: true,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), KeyUsage: x509.KeyUsageCertSign,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTemplate, rootTemplate, rootKey.Public(), rootKey)
	require.NoError(t, err)
	root, err := x509.ParseCertificate(rootDER)
	require.NoError(t, err)
	rootPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: rootDER}))

	store, err := castore.Open(pki, externalPKICluster)
	require.NoError(t, err)
	for i, ca := range []struct{ name, label string }{
		{castore.KubernetesCA, "kubernetes"}, {castore.EtcdCA, "etcd"}, {castore.FrontProxyCA, "front-proxy"},
	} {
		key, keyPEM, err := clusterpki.GenerateCAKey()
		require.NoError(t, err)
		template := &x509.Certificate{
			SerialNumber: big.NewInt(int64(i + 2)), Subject: pkix.Name{CommonName: externalpki.CommonName(externalPKICluster, ca.label)},
			IsCA: true, BasicConstraintsValid: true, MaxPathLenZero: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
			NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		}
		der, err := x509.CreateCertificate(rand.Reader, template, root, key.Public(), rootKey)
		require.NoError(t, err)
		certPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
		response, err := json.Marshal(map[string]any{"data": map[string]string{"certificate": certPEM, "issuing_ca": rootPEM}})
		require.NoError(t, err)
		require.NoError(t, store.WriteKey(ca.name, keyPEM))
		require.NoError(t, store.WriteVaultResponse(ca.name, response))
		require.NoError(t, store.WriteCert(ca.name, []byte(certPEM)))
	}
	sum := sha512.Sum384(root.Raw)
	return hex.EncodeToString(sum[:])
}
