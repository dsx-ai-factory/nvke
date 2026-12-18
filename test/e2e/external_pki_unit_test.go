// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const externalPKITestClusterID = "0b8d6f4e-5c1a-4c39-9a51-2f6c8f1d7e10"

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// newTestCA returns a CA named cn. A nil parent makes it self-signed; maxPathLen -1 leaves the path length unlimited.
func newTestCA(t *testing.T, cn string, parent *testCA, maxPathLen int) testCA {
	t.Helper()
	return newTestCAWithKeyUsage(t, cn, parent, maxPathLen, x509.KeyUsageCertSign|x509.KeyUsageCRLSign|x509.KeyUsageDigitalSignature)
}

// newTestCAWithKeyUsage is newTestCA with the given key usage.
func newTestCAWithKeyUsage(t *testing.T, cn string, parent *testCA, maxPathLen int, keyUsage x509.KeyUsage) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              keyUsage,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	switch {
	case maxPathLen == 0:
		template.MaxPathLenZero = true
	case maxPathLen > 0:
		template.MaxPathLen = maxPathLen
	default:
		template.MaxPathLen = -1
	}
	issuer, signer := template, key
	if parent != nil {
		issuer, signer = parent.cert, parent.key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, issuer, &key.PublicKey, signer)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return testCA{cert: cert, key: key}
}

func pemOf(certs ...*x509.Certificate) []byte {
	out := make([]byte, 0, 1024*len(certs))
	for _, cert := range certs {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})...)
	}
	return out
}

func TestUnit_CheckTrustFile(t *testing.T) {
	root := newTestCA(t, "nvke-root", nil, -1)
	otherRoot := newTestCA(t, "nvke-root", nil, -1)
	kubernetesCA := externalPKICAs[0]
	good := newTestCA(t, externalPKITestClusterID+"-kubernetes-ca", &root, 0)

	tests := []struct {
		name    string
		data    []byte
		wantErr string
	}{
		{name: "the cluster's intermediate alone", data: pemOf(good.cert)},
		{name: "intermediate with the root after it", data: pemOf(good.cert, root.cert), wantErr: "holds 2 certificates"},
		{name: "the root alone", data: pemOf(root.cert), wantErr: "common name"},
		{name: "kubeadm's self-signed fallback", data: pemOf(newTestCA(t, externalPKITestClusterID+"-kubernetes-ca", nil, -1).cert), wantErr: "self-signed"},
		{name: "another cluster's CA", data: pemOf(newTestCA(t, "4f1b2c3d-0000-4000-8000-000000000000-kubernetes-ca", &root, 0).cert), wantErr: "common name"},
		{name: "signed by another root", data: pemOf(newTestCA(t, externalPKITestClusterID+"-kubernetes-ca", &otherRoot, 0).cert), wantErr: "not signed by the root"},
		{name: "path length above zero", data: pemOf(newTestCA(t, externalPKITestClusterID+"-kubernetes-ca", &root, 1).cert), wantErr: "path length"},
		{name: "a CA that cannot sign certificates", data: pemOf(newTestCAWithKeyUsage(t, externalPKITestClusterID+"-kubernetes-ca", &root, 0, x509.KeyUsageDigitalSignature).cert), wantErr: "certificate-signing"},
		{name: "unlimited path length", data: pemOf(newTestCA(t, externalPKITestClusterID+"-kubernetes-ca", &root, -1).cert), wantErr: "path length"},
		{name: "empty file", data: nil, wantErr: "holds 0 certificates"},
		{name: "a key where a certificate belongs", data: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: []byte{1}}), wantErr: "EC PRIVATE KEY"},
		{name: "trailing garbage", data: append(pemOf(good.cert), []byte("not pem")...), wantErr: "not PEM"},
		{name: "leading garbage", data: append([]byte("not pem\n"), pemOf(good.cert)...), wantErr: "not PEM"},
		{name: "garbage between certificates", data: append(append(pemOf(good.cert), []byte("not pem\n")...), pemOf(good.cert)...), wantErr: "not PEM"},
		{name: "a malformed block before the certificate", data: append([]byte("-----BEGIN CERTIFICATE-----\nnot base64\n"), pemOf(good.cert)...), wantErr: "not PEM"},
		{name: "whitespace around the certificate", data: append(append([]byte("\n "), pemOf(good.cert)...), []byte("\n\n")...)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cert, err := checkTrustFile(tt.data, root.cert, externalPKITestClusterID, kubernetesCA)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, good.cert.Raw, cert.Raw)
		})
	}
}

func TestUnit_AgentRecordsFor(t *testing.T) {
	log := []byte(`Started nvke-agent.service.
{"level":"WARN","msg":"vault is not ready, retrying","cluster_uuid":"` + externalPKITestClusterID + `","err":"logging in to vault as jwt/nvke-node-agent: vault returned http 503: Vault is sealed"}
{"level":"INFO","msg":"cluster CAs signed by vault","cluster_uuid":"4f1b2c3d-0000-4000-8000-000000000000"}
{"level":"INFO","msg":"cluster CAs signed by vault","cluster_uuid":"` + externalPKITestClusterID + `"}
`)
	records := agentRecordsFor(log, externalPKITestClusterID)
	require.Len(t, records, 2)
	require.Equal(t, agentVaultNotReadyMsg, records[0].Msg)
	require.Contains(t, records[0].Err, "http 503")
	require.Equal(t, agentCAsSignedMsg, records[1].Msg)
}

func TestUnit_VaultUnavailable(t *testing.T) {
	tests := []struct {
		name string
		err  string
		want bool
	}{
		{name: "sealed", err: "logging in to vault as jwt/nvke-node-agent: vault returned http 503: Vault is sealed", want: true},
		{name: "unreachable", err: `logging in to vault as jwt/nvke-node-agent: calling vault: Post "https://192.0.2.1:30446/v1/auth/jwt/login": dial tcp 192.0.2.1:30446: connect: connection refused`, want: true},
		{name: "connection lost", err: "logging in to vault as jwt/nvke-node-agent: reading vault response: unexpected EOF", want: true},
		{name: "JWT source not ready", err: "fetching jwt for vault audience nvke-vault: rpc error: code = Unavailable", want: false},
		{name: "rate limited", err: "logging in to vault as jwt/nvke-node-agent: vault returned http 429", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, vaultUnavailable(tt.err))
		})
	}
}

func TestUnit_DevUnsealKey(t *testing.T) {
	tests := []struct {
		name    string
		logs    string
		want    string
		wantErr bool
	}{
		{
			name: "dev server banner",
			logs: "WARNING! dev mode is enabled!\n\nYou may need to set the following environment variables:\n\n" +
				"    $ export BAO_ADDR='http://127.0.0.1:8202'\n\nUnseal Key: example-unseal-key\nRoot Token: example-token\n",
			want: "example-unseal-key",
		},
		{name: "no banner", logs: "core: vault is unsealed\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := devUnsealKey([]byte(tt.logs))
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestUnit_OpensslVerifyCode(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		want    int
		wantErr bool
	}{
		{name: "verified", output: "---\nSSL handshake has read 1234 bytes\n    Verify return code: 0 (ok)\n---\n", want: 0},
		{name: "no root", output: "verify error:num=2:unable to get issuer certificate\n    Verify return code: 2 (unable to get issuer certificate)\n", want: 2},
		{name: "connection refused", output: "connect:errno=111\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := opensslVerifyCode(tt.output)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestUnit_HostPort(t *testing.T) {
	tests := map[string]string{
		"https://172.31.1.1:6443": "172.31.1.1:6443",
		"https://tenant.example":  "tenant.example:443",
		"https://[fd00::1]:6443":  "[fd00::1]:6443",
	}
	for server, want := range tests {
		t.Run(server, func(t *testing.T) {
			got, err := hostPort(server)
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}

func TestClusterAgentJWT(t *testing.T) {
	const nodeID = "11111111-2222-4333-8444-555555555555"
	id := externalPKITestClusterID
	// CAPD uses the non-TLS-JWT identity produced by ClusterScopedNodeAgentID.
	native := "spiffe://example.test/cp-node-agent/cluster/" + id + "/bm/" + nodeID
	tokenFor := func(subject string) string {
		claims, err := json.Marshal(map[string]string{"sub": subject})
		require.NoError(t, err)
		return "header." + base64.RawURLEncoding.EncodeToString(claims) + ".signature"
	}
	for _, tt := range []struct {
		name    string
		subject string
		want    bool
	}{
		{name: "CAPD native cluster identity", subject: native, want: true},
		{name: "another cluster", subject: "spiffe://example.test/cp-node-agent/cluster/another-cluster/bm/" + nodeID},
		{name: "legacy host identity", subject: "spiffe://example.test/host/" + nodeID},
		{name: "tenant exchange input is not the CAPD identity", subject: "spiffe://example.test/tenant/t1/service/cp-node-agent/cluster/" + id + "/bm/" + nodeID},
		{name: "missing node", subject: "spiffe://example.test/cp-node-agent/cluster/" + id + "/bm/"},
		{name: "extra path", subject: native + "/other"},
		{name: "nested service path", subject: "spiffe://example.test/other/cp-node-agent/cluster/" + id + "/bm/" + nodeID},
		{name: "wrong scheme", subject: "https://example.test/cp-node-agent/cluster/" + id + "/bm/" + nodeID},
	} {
		t.Run(tt.name, func(t *testing.T) {
			token := tokenFor(tt.subject)
			// SPIRE's CLI prints the SVID response and JWT bundles as an array.
			raw, err := json.Marshal([]any{map[string]any{"svids": []any{map[string]string{"svid": token}}}, map[string]any{"bundles": map[string]any{}}})
			require.NoError(t, err)
			got, err := clusterAgentJWT(raw, id)
			if tt.want {
				require.NoError(t, err)
				require.Equal(t, token, got)
			} else {
				require.Error(t, err)
				require.Empty(t, got)
				require.NotContains(t, err.Error(), token)
			}
		})
	}
	_, err := clusterAgentJWT([]byte("malformed credential response"), id)
	require.Error(t, err)
	require.NotContains(t, err.Error(), "malformed credential response")
}

func TestExternalPKIFixturesRequireFreshClusters(t *testing.T) {
	for _, tt := range []struct {
		name       string
		pkiFixture bool
		reuse      string
		wantErr    bool
	}{
		{name: "fresh PKI fixture", pkiFixture: true},
		{name: "reused PKI fixture", pkiFixture: true, reuse: "existing", wantErr: true},
		{name: "ordinary fixture may reuse", reuse: "existing"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := validateExternalPKIReuse(tt.pkiFixture, tt.reuse)
			if tt.wantErr {
				require.ErrorContains(t, err, "lifecycle.reuseCluster is unsupported")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestExternalPKIRestartsRequireOriginalComponents(t *testing.T) {
	before := map[string]string{"etcd/node-a": "old"}
	for _, tt := range []struct {
		name    string
		after   map[string]string
		wantErr string
	}{
		{name: "same component restarted", after: map[string]string{"etcd/node-a": "new"}},
		{name: "replacement node is not the original component", after: map[string]string{"etcd/node-b": "new"}, wantErr: "has no running container"},
		{name: "empty container ID", after: map[string]string{"etcd/node-a": ""}, wantErr: "has no running container"},
		{name: "original container still running", after: map[string]string{"etcd/node-a": "old"}, wantErr: "did not restart"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := checkExternalPKIRestarts(before, tt.after)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
