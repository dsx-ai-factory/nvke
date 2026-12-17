// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package activities

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	nvkeproto "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent"
	"github.com/dsx-ai-factory/nvke/controller/internal/agent/agenttest"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllerconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

const (
	testVaultAddress = "https://vault.example.test:8200"
	testVaultCAPEM   = "-----BEGIN CERTIFICATE-----\nlive vault CA\n-----END CERTIFICATE-----\n"
	testCATTL        = 365 * 24 * time.Hour
)

// testLivePKI is the live pki section. Its pinned fields differ from testPinnedPKI on purpose: only the address and
// CA bundle may come from it.
func testLivePKI() controllerconfig.PKIConfig {
	return controllerconfig.PKIConfig{
		Enabled: true,
		Vault: controllerconfig.PKIVaultConfig{
			Address:      testVaultAddress,
			Namespace:    "live-namespace",
			CABundle:     testVaultCAPEM,
			JWTAuthMount: "live-jwt",
			PKIMount:     "live-pki",
		},
		RootIssuerID:   "00000000-0000-0000-0000-000000000000",
		RootCertSHA384: "00",
		AgentAudience:  "live-audience",
		CATTL:          metav1.Duration{Duration: time.Hour},
	}
}

func testPinnedPKI(clusterID uuid.UUID) *db.ClusterExternalPKI {
	return &db.ClusterExternalPKI{
		VaultNamespace: "nvke",
		JWTAuthMount:   "nvke-jwt",
		PKIMount:       "nvke-pki",
		RootIssuerID:   "8b0e1f3c-2d4a-4b6c-9e8f-0a1b2c3d4e5f",
		RootCertSHA384: "ab" + fmt.Sprintf("%094d", 0),
		AgentAudience:  "nvke:pki:agent",
		CATTLSeconds:   int64(testCATTL / time.Second),
		VaultRole:      db.ClusterVaultNamePrefix + clusterID.String(),
		VaultPolicy:    db.ClusterVaultNamePrefix + clusterID.String(),
	}
}

func requireNonRetryable(t *testing.T, err error, want bool) {
	t.Helper()
	var applicationErr *temporal.ApplicationError
	if !want && !errors.As(err, &applicationErr) {
		return
	}
	require.ErrorAs(t, err, &applicationErr)
	require.Equal(t, want, applicationErr.NonRetryable(), "error: %v", err)
}

func TestKubeadmInitExternalPKI(t *testing.T) {
	tests := []struct {
		name             string
		pinned           bool
		livePKI          bool
		pkiOff           bool
		agentUnsupported bool
		agentSupportErr  error
		wantErr          string
		wantNonRetryable bool
		wantSupportCalls int
		wantInitRequests int
		wantOption       bool
	}{
		{
			name:             "a supported agent gets the pinned option with the live address and CA",
			pinned:           true,
			livePKI:          true,
			wantSupportCalls: 1,
			wantInitRequests: 1,
			wantOption:       true,
		},
		{
			name:             "an agent that does not know external_pki is refused without retry",
			pinned:           true,
			livePKI:          true,
			agentUnsupported: true,
			wantErr:          "cannot have the cluster CAs signed by Vault",
			wantNonRetryable: true,
			wantSupportCalls: 1,
		},
		{
			name:             "a failed capability check is retried",
			pinned:           true,
			livePKI:          true,
			agentSupportErr:  errors.New("reflection unavailable"),
			wantErr:          "reflection unavailable",
			wantSupportCalls: 1,
		},
		{
			name:             "pki turned off after the cluster pinned it still sends the option",
			pinned:           true,
			livePKI:          true,
			pkiOff:           true,
			wantSupportCalls: 1,
			wantInitRequests: 1,
			wantOption:       true,
		},
		{
			name:             "no Vault address in the live configuration is refused without retry",
			pinned:           true,
			wantErr:          "pki.vault.address is empty in nvke-controller-config",
			wantNonRetryable: true,
		},
		{
			name:             "a cluster without external PKI sends no option and asks nothing",
			livePKI:          true,
			wantInitRequests: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster, initialNode, nodeSet, nodePool := snapshotInitRecords()
			if tt.pinned {
				cluster.ExternalPKI = testPinnedPKI(cluster.ID)
			}
			database := snapshotInitDatabase(cluster, initialNode, nodeSet, nodePool)
			fakeAgent := &snapshotWiringAgent{
				FakeClient: &agenttest.FakeClient{ExternalPKIUnsupported: tt.agentUnsupported, ExternalPKISupportErr: tt.agentSupportErr},
				initStatus: true,
			}
			a := snapshotActivities(database, fakeAgent, snapshotSharedConfig())
			if tt.livePKI {
				live := testLivePKI()
				live.Enabled = !tt.pkiOff
				WithPKI(live)(a)
			}

			err := executeSnapshotInit(t, a, KubeadmInitInput{ClusterID: cluster.ID, InitialNodeID: initialNode.ID})

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				requireNonRetryable(t, err, tt.wantNonRetryable)
			} else {
				require.NoError(t, err)
			}
			assert.Len(t, fakeAgent.ExternalPKISupportCalls, tt.wantSupportCalls)
			require.Len(t, fakeAgent.initRequests, tt.wantInitRequests)
			if tt.wantInitRequests == 0 {
				return
			}
			got := fakeAgent.initRequests[0].GetExternalPki()
			if !tt.wantOption {
				assert.Nil(t, got)
				return
			}
			want := &nvkeproto.ExternalPKI{
				VaultAddress:   testVaultAddress,
				VaultNamespace: "nvke",
				VaultCaPem:     testVaultCAPEM,
				JwtAuthMount:   "nvke-jwt",
				JwtRole:        "nvke-cluster-" + cluster.ID.String(),
				JwtAudience:    "nvke:pki:agent",
				PkiMount:       "nvke-pki",
				RootIssuerId:   "8b0e1f3c-2d4a-4b6c-9e8f-0a1b2c3d4e5f",
				RootCertSha384: cluster.ExternalPKI.RootCertSHA384,
				ClusterUuid:    cluster.ID.String(),
				CaTtlSeconds:   int64(testCATTL / time.Second),
			}
			assert.True(t, proto.Equal(want, got), "external PKI option:\n got %v\nwant %v", got, want)
		})
	}
}

// initAlreadyStartedAgent reports a kubeadm init already under way, then finished.
type initAlreadyStartedAgent struct {
	*snapshotWiringAgent
	initStatus string
	calls      int
}

func (f *initAlreadyStartedAgent) GetKubeadmStatus(context.Context, db.Node) (*nvkeproto.KubeadmStatusResponse, error) {
	f.calls++
	if f.calls == 1 {
		return &nvkeproto.KubeadmStatusResponse{KubeadmPhase: kubeadmPhaseInit, KubeadmStatus: f.initStatus}, nil
	}
	return &nvkeproto.KubeadmStatusResponse{KubeadmPhase: kubeadmPhaseInit, KubeadmStatus: kubeadmStatusReady, CniInstallStatus: cniStatusReady}, nil
}

func TestKubeadmInitExternalPKIRetryDoesNotResend(t *testing.T) {
	for _, initStatus := range []string{kubeadmStatusPending, kubeadmStatusReady} {
		t.Run(initStatus, func(t *testing.T) {
			cluster, initialNode, nodeSet, nodePool := snapshotInitRecords()
			cluster.ExternalPKI = testPinnedPKI(cluster.ID)
			database := snapshotInitDatabase(cluster, initialNode, nodeSet, nodePool)
			wiring := &snapshotWiringAgent{FakeClient: &agenttest.FakeClient{}}
			fakeAgent := &initAlreadyStartedAgent{snapshotWiringAgent: wiring, initStatus: initStatus}
			a := snapshotActivities(database, wiring, snapshotSharedConfig())
			a.nodeAgentClient = fakeAgent
			// Even with pki since turned off, an init already under way is only waited for.

			err := executeSnapshotInit(t, a, KubeadmInitInput{ClusterID: cluster.ID, InitialNodeID: initialNode.ID})

			require.NoError(t, err)
			assert.Empty(t, wiring.initRequests)
			assert.Empty(t, wiring.ExternalPKISupportCalls)
		})
	}
}

func TestKubeadmInitError(t *testing.T) {
	node := db.Node{Name: "cp-0"}
	withPKI := &nvkeproto.KubeadmInitRequest{ExternalPki: &nvkeproto.ExternalPKI{}}
	withoutPKI := &nvkeproto.KubeadmInitRequest{}

	tests := []struct {
		name             string
		req              *nvkeproto.KubeadmInitRequest
		err              error
		wantNonRetryable bool
	}{
		{name: "external PKI refused as invalid", req: withPKI, err: status.Error(codes.InvalidArgument, "bad option"), wantNonRetryable: true},
		{name: "external PKI refused for a missing JWT source", req: withPKI, err: status.Error(codes.FailedPrecondition, "no JWT source"), wantNonRetryable: true},
		{name: "external PKI on an agent that drops it", req: withPKI, err: fmt.Errorf("node cp-0 %w", agent.ErrExternalPKIUnsupported), wantNonRetryable: true},
		{name: "external PKI with an unreachable agent is retried", req: withPKI, err: status.Error(codes.Unavailable, "connection refused")},
		{name: "without external PKI an invalid argument keeps today's retry", req: withoutPKI, err: status.Error(codes.InvalidArgument, "bad")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := kubeadmInitError(node, tt.req, fmt.Errorf("failed to execute kubeadm init on node cp-0: %w", tt.err))

			require.Error(t, err)
			requireNonRetryable(t, err, tt.wantNonRetryable)
			if !tt.wantNonRetryable {
				assert.ErrorIs(t, err, tt.err)
			}
		})
	}
}

// testCAChain is a root and the cluster CAs it signed, as Vault would.
type testCAChain struct {
	rootKey  *ecdsa.PrivateKey
	root     *x509.Certificate
	issuedAt time.Time
}

func newTestCAChain(t *testing.T, issuedAt time.Time) *testCAChain {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "nvke-root"},
		NotBefore:             issuedAt.Add(-time.Hour),
		NotAfter:              issuedAt.Add(20 * 365 * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	root, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCAChain{rootKey: key, root: root, issuedAt: issuedAt}
}

type testCAOptions struct {
	selfSigned bool
	// ownKeyOtherIssuer signs with the CA's own key but names another issuer, so only the signature gives it away.
	ownKeyOtherIssuer bool
	notCA             bool
	pathLen           int // -1 leaves the path length unlimited
	lifetime          time.Duration
}

// sign returns a CA with commonName. By default the root signs it, backdated 30s as Vault does, for testCATTL with a
// path length of 0.
func (c *testCAChain) sign(t *testing.T, commonName string, opts testCAOptions) *x509.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	require.NoError(t, err)
	lifetime := testCATTL
	if opts.lifetime != 0 {
		lifetime = opts.lifetime
	}
	notBefore := c.issuedAt.Add(-30 * time.Second)
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: commonName},
		NotBefore:             notBefore,
		NotAfter:              c.issuedAt.Add(lifetime),
		IsCA:                  !opts.notCA,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		MaxPathLen:            opts.pathLen,
		MaxPathLenZero:        opts.pathLen == 0 && !opts.notCA,
	}
	parent, signer := c.root, any(c.rootKey)
	switch {
	case opts.selfSigned:
		parent, signer = template, key
	case opts.ownKeyOtherIssuer:
		other := *template
		other.Subject = pkix.Name{CommonName: "not-the-subject"}
		parent, signer = &other, key
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, &key.PublicKey, signer)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

func testKubeconfig(t *testing.T, ca *x509.Certificate) []byte {
	t.Helper()
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters["kubernetes"] = &clientcmdapi.Cluster{
		Server:                   "https://192.0.2.10:6443",
		CertificateAuthorityData: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw}),
	}
	cfg.AuthInfos["kubernetes-admin"] = &clientcmdapi.AuthInfo{Token: "example-token"}
	cfg.Contexts["kubernetes-admin@kubernetes"] = &clientcmdapi.Context{Cluster: "kubernetes", AuthInfo: "kubernetes-admin"}
	cfg.CurrentContext = "kubernetes-admin@kubernetes"
	raw, err := clientcmd.Write(*cfg)
	require.NoError(t, err)
	return raw
}

func observe(credential string, cert *x509.Certificate) *nvkeproto.KubernetesCertificateObservation {
	sum := sha256.Sum256(cert.Raw)
	return &nvkeproto.KubernetesCertificateObservation{
		Credential:          credential,
		State:               nvkeproto.KubernetesCertificateObservation_STATE_AVAILABLE,
		NotAfterUnixSeconds: cert.NotAfter.Unix(),
		CertificateSha256:   hex.EncodeToString(sum[:]),
	}
}

// signFunc signs a CA under the test root.
type signFunc func(commonName string, opts testCAOptions) *x509.Certificate

// externalPKIFixture is a cluster whose CAs check out, which each test case then breaks in one way.
type externalPKIFixture struct {
	clusterID  uuid.UUID
	pinned     db.ClusterExternalPKI
	kubeconfig []byte
	inspection *nvkeproto.InspectKubernetesCertificatesResponse
	now        time.Time
}

func newExternalPKIFixture(t *testing.T, mutate func(sign signFunc, clusterID uuid.UUID, certs map[string]*x509.Certificate)) externalPKIFixture {
	t.Helper()
	clusterID := uuid.New()
	now := time.Now().Truncate(time.Second)
	chain := newTestCAChain(t, now.Add(-2*time.Minute))
	certs := map[string]*x509.Certificate{}
	for _, ca := range externalPKICAs() {
		certs[ca.credential] = chain.sign(t, externalPKICommonName(clusterID, ca.label), testCAOptions{})
	}
	if mutate != nil {
		mutate(func(commonName string, opts testCAOptions) *x509.Certificate { return chain.sign(t, commonName, opts) }, clusterID, certs)
	}
	// A mutation stores "kubeconfig" to have the kubeconfig trust another CA than the node's ca.crt.
	kubeconfigCA := certs["kubernetes-ca"]
	if replaced := certs["kubeconfig"]; replaced != nil {
		kubeconfigCA = replaced
	}
	inspection := &nvkeproto.InspectKubernetesCertificatesResponse{Certificates: []*nvkeproto.KubernetesCertificateObservation{
		{Credential: "apiserver", State: nvkeproto.KubernetesCertificateObservation_STATE_AVAILABLE, NotAfterUnixSeconds: now.Add(365 * 24 * time.Hour).Unix()},
	}}
	for _, ca := range externalPKICAs() {
		if cert := certs[ca.credential]; cert != nil {
			inspection.Certificates = append(inspection.Certificates, observe(ca.credential, cert))
		}
	}
	return externalPKIFixture{
		clusterID:  clusterID,
		pinned:     *testPinnedPKI(clusterID),
		kubeconfig: testKubeconfig(t, kubeconfigCA),
		inspection: inspection,
		now:        now,
	}
}

func TestCheckExternalPKICAs(t *testing.T) {
	tenYears := 10 * 365 * 24 * time.Hour
	tests := []struct {
		name    string
		mutate  func(sign signFunc, clusterID uuid.UUID, certs map[string]*x509.Certificate)
		pinTTL  time.Duration
		checkAt time.Duration // when the check runs, after the fixture's now
		wantErr string
	}{
		{name: "intermediates Vault signed pass"},
		{
			name: "a CA kubeadm self-signed is refused",
			mutate: func(sign signFunc, _ uuid.UUID, certs map[string]*x509.Certificate) {
				certs["kubernetes-ca"] = sign("kubernetes", testCAOptions{selfSigned: true, pathLen: -1, lifetime: tenYears})
			},
			wantErr: "kubernetes CA: is self-signed",
		},
		{
			name: "a self-signed CA with the cluster's common name is refused",
			mutate: func(sign signFunc, clusterID uuid.UUID, certs map[string]*x509.Certificate) {
				certs["kubernetes-ca"] = sign(externalPKICommonName(clusterID, "kubernetes"), testCAOptions{selfSigned: true})
			},
			wantErr: "kubernetes CA: is self-signed",
		},
		{
			name: "a CA signed by its own key under another issuer name is refused",
			mutate: func(sign signFunc, clusterID uuid.UUID, certs map[string]*x509.Certificate) {
				certs["kubernetes-ca"] = sign(externalPKICommonName(clusterID, "kubernetes"), testCAOptions{ownKeyOtherIssuer: true})
			},
			wantErr: "kubernetes CA: is self-signed: its own key verifies its signature",
		},
		{
			name: "another cluster's common name is refused",
			mutate: func(sign signFunc, _ uuid.UUID, certs map[string]*x509.Certificate) {
				certs["kubernetes-ca"] = sign(externalPKICommonName(uuid.New(), "kubernetes"), testCAOptions{})
			},
			wantErr: "kubernetes CA: common name is",
		},
		{
			name: "a certificate that is not a CA is refused",
			mutate: func(sign signFunc, clusterID uuid.UUID, certs map[string]*x509.Certificate) {
				certs["kubernetes-ca"] = sign(externalPKICommonName(clusterID, "kubernetes"), testCAOptions{notCA: true})
			},
			wantErr: "kubernetes CA: is not a CA",
		},
		{
			name: "a CA that may sign further CAs is refused",
			mutate: func(sign signFunc, clusterID uuid.UUID, certs map[string]*x509.Certificate) {
				certs["kubernetes-ca"] = sign(externalPKICommonName(clusterID, "kubernetes"), testCAOptions{pathLen: -1})
			},
			wantErr: "kubernetes CA: may sign further CAs",
		},
		{
			name:    "a kubernetes CA living other than caTTL is refused",
			pinTTL:  30 * 24 * time.Hour,
			wantErr: "kubernetes CA: lives",
		},
		{
			name: "a kubernetes CA living caTTL within the tolerance passes",
			mutate: func(sign signFunc, clusterID uuid.UUID, certs map[string]*x509.Certificate) {
				certs["kubernetes-ca"] = sign(externalPKICommonName(clusterID, "kubernetes"), testCAOptions{lifetime: testCATTL + 2*time.Minute})
			},
		},
		{
			name: "an etcd CA kubeadm self-signed for ten years is refused",
			mutate: func(sign signFunc, _ uuid.UUID, certs map[string]*x509.Certificate) {
				certs["etcd-ca"] = sign("etcd-ca", testCAOptions{selfSigned: true, pathLen: -1, lifetime: tenYears})
			},
			wantErr: "etcd CA: expires",
		},
		{
			name: "a front-proxy CA expiring too soon is refused",
			mutate: func(sign signFunc, clusterID uuid.UUID, certs map[string]*x509.Certificate) {
				certs["front-proxy-ca"] = sign(externalPKICommonName(clusterID, "front-proxy"), testCAOptions{lifetime: testCATTL / 2})
			},
			wantErr: "front-proxy CA: expires",
		},
		{
			name: "a missing etcd CA is refused",
			mutate: func(_ signFunc, _ uuid.UUID, certs map[string]*x509.Certificate) {
				delete(certs, "etcd-ca")
			},
			wantErr: "etcd CA: the node reports no readable etcd-ca certificate",
		},
		{
			name:    "CAs that have expired by the time of the check are refused",
			checkAt: testCATTL + time.Hour,
			wantErr: "kubernetes CA: is not valid at",
		},
		{
			name:    "CAs that are not valid yet at the time of the check are refused",
			checkAt: -time.Hour,
			wantErr: "kubernetes CA: is not valid at",
		},
		{
			name: "a kubeconfig that trusts another CA than ca.crt is refused",
			mutate: func(sign signFunc, clusterID uuid.UUID, certs map[string]*x509.Certificate) {
				certs["kubeconfig"] = sign(externalPKICommonName(clusterID, "kubernetes"), testCAOptions{})
			},
			wantErr: "kubernetes CA: the node's ca.crt has SHA-256",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fixture := newExternalPKIFixture(t, tt.mutate)
			if tt.pinTTL != 0 {
				fixture.pinned.CATTLSeconds = int64(tt.pinTTL / time.Second)
			}

			err := checkExternalPKICAs(fixture.pinned, fixture.clusterID, fixture.kubeconfig, fixture.inspection, fixture.now.Add(tt.checkAt))

			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCheckExternalPKICAsRefusesAKubeconfigWithoutCA(t *testing.T) {
	fixture := newExternalPKIFixture(t, nil)
	cfg, err := clientcmd.Load(fixture.kubeconfig)
	require.NoError(t, err)
	cfg.Clusters["kubernetes"].CertificateAuthorityData = nil
	raw, err := clientcmd.Write(*cfg)
	require.NoError(t, err)

	err = checkExternalPKICAs(fixture.pinned, fixture.clusterID, raw, fixture.inspection, fixture.now)

	require.ErrorContains(t, err, "carries no CA data")
}

func TestVerifyExternalPKI(t *testing.T) {
	good := newExternalPKIFixture(t, nil)
	selfSigned := newExternalPKIFixture(t, func(sign signFunc, _ uuid.UUID, certs map[string]*x509.Certificate) {
		certs["kubernetes-ca"] = sign("kubernetes", testCAOptions{selfSigned: true, pathLen: -1})
	})

	tests := []struct {
		name             string
		pinned           bool
		fixture          externalPKIFixture
		kubeconfigErr    error
		inspectErr       error
		wantErr          string
		wantNonRetryable bool
		wantAgentCalls   int
	}{
		{name: "a cluster without external PKI is not checked", fixture: good},
		{name: "Vault-signed CAs pass", pinned: true, fixture: good, wantAgentCalls: 1},
		{
			name: "self-signed CAs fail without retry", pinned: true, fixture: selfSigned, wantAgentCalls: 1,
			wantErr: "kubernetes CA: is self-signed", wantNonRetryable: true,
		},
		{
			name: "an unreachable agent is retried", pinned: true, fixture: good, wantAgentCalls: 1,
			kubeconfigErr: status.Error(codes.Unavailable, "connection refused"), wantErr: "connection refused",
		},
		{
			name: "an agent that cannot inspect certificates fails without retry", pinned: true, fixture: good, wantAgentCalls: 1,
			inspectErr: status.Error(codes.Unimplemented, "unknown method"), wantErr: "cannot report its certificates", wantNonRetryable: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := db.Cluster{ID: tt.fixture.clusterID}
			if tt.pinned {
				cluster.ExternalPKI = &tt.fixture.pinned
			}
			node := db.Node{ID: uuid.New(), ClusterID: cluster.ID, Name: "cp-0", ControlPlane: true}
			database := &testutil.MockDB{}
			database.On("GetCluster", mock.Anything, cluster.ID).Return(cluster, nil).Once()
			database.On("GetNode", mock.Anything, node.ID).Return(node, nil).Maybe()
			inspectCalls := 0
			fakeAgent := &agenttest.FakeClient{
				Kubeconfigs:      map[uuid.UUID]string{node.ID: string(tt.fixture.kubeconfig)},
				KubeconfigErrors: map[uuid.UUID]error{node.ID: tt.kubeconfigErr},
				InspectKubernetesCertificatesHook: func(context.Context, db.Node) (*nvkeproto.InspectKubernetesCertificatesResponse, error) {
					inspectCalls++
					if tt.inspectErr != nil {
						return nil, tt.inspectErr
					}
					return tt.fixture.inspection, nil
				},
			}
			a := &Activities{db: database, nodeAgentClient: fakeAgent}

			env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
			env.RegisterActivity(a.VerifyExternalPKI)
			_, err := env.ExecuteActivity(a.VerifyExternalPKI, VerifyExternalPKIInput{ClusterID: cluster.ID, InitialNodeID: node.ID})

			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
				requireNonRetryable(t, err, tt.wantNonRetryable)
			}
			assert.Len(t, fakeAgent.GetKubeconfigCalls, tt.wantAgentCalls)
			database.AssertExpectations(t)
		})
	}
}
