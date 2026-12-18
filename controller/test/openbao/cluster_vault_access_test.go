//go:build openbao_integration

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package openbao

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dsx-ai-factory/nvke/agent/pkg/vault"

	"github.com/dsx-ai-factory/nvke/controller/api/testutil/oidc"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllerconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/spiffe"
	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/activities"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

// trustDomain is the SPIFFE trust domain of the controller and of the agents' JWT-SVIDs in these tests.
const trustDomain = "example.test"

// clusterVaultFixture is a namespace prepared by setup-vault-pki.sh on an https server, and the controller's
// activities pointed at it.
type clusterVaultFixture struct {
	s        *server
	jwks     *oidc.Server
	pki      controllerconfig.PKIConfig
	db       *testutil.MockDB
	acts     *activities.Activities
	clusters map[uuid.UUID]db.Cluster
}

func newClusterVaultFixture(t *testing.T) *clusterVaultFixture {
	t.Helper()
	s := startTLSServer(t)
	jwks, args := startIssuer(t)
	runScript(t, vaultEnv(s), args...)

	issuer := s.do(t, s.rootToken, "nvke", http.MethodGet, "nvke-pki/issuer/nvke-root", nil)
	require.Equal(t, http.StatusOK, issuer.status, string(issuer.raw))
	issuerID, ok := issuer.data["issuer_id"].(string)
	require.True(t, ok, "no issuer_id in %s", issuer.raw)

	f := &clusterVaultFixture{s: s, jwks: jwks, db: &testutil.MockDB{}, clusters: map[uuid.UUID]db.Cluster{}}
	f.pki = controllerconfig.PKIConfig{
		Enabled: true,
		Vault: controllerconfig.PKIVaultConfig{
			Address: s.url(), Namespace: "nvke", CABundle: string(s.caPEM), JWTAuthMount: "nvke-jwt", PKIMount: "nvke-pki",
		},
		RootIssuerID:   issuerID,
		RootCertSHA384: "unused-here",
		AgentAudience:  "nvke:pki:agent",
		CATTL:          metav1.Duration{Duration: 24 * time.Hour},
		ControllerLogin: controllerconfig.PKIControllerLoginConfig{
			Role: "nvke-controller", Audience: "nvke:pki:controller",
		},
	}
	// The controller's JWT-SVID: what SPIRE would hand it for the configured audience.
	fetch := func(_ context.Context, audience string) (string, error) {
		return jwks.Sign(oidc.TokenSpec{Audience: []string{audience}, Claims: map[string]any{"sub": controllerSubject}})
	}
	f.acts = activities.NewActivities(config.Config{}, f.db, nil, nil, trustDomain, nil, "",
		activities.WithPKI(f.pki), activities.WithJWTSVIDFetcher(fetch))
	return f
}

// newCluster records an external-PKI cluster pinned to the fixture's namespace.
func (f *clusterVaultFixture) newCluster(t *testing.T) db.Cluster {
	t.Helper()
	id := uuid.New()
	ext, err := db.NewClusterExternalPKI(f.pki, id)
	require.NoError(t, err)
	cluster := db.Cluster{ID: id, ExternalPKI: ext}
	f.clusters[id] = cluster
	f.db.On("GetCluster", mock.Anything, id).Return(cluster, nil)
	return cluster
}

// ensure runs EnsureClusterVaultAccess for cluster as Temporal would.
func (f *clusterVaultFixture) ensure(t *testing.T, cluster uuid.UUID) error {
	t.Helper()
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivity(f.acts)
	_, err := env.ExecuteActivity(f.acts.EnsureClusterVaultAccess, activities.EnsureClusterVaultAccessInput{ClusterID: cluster})
	return err
}

// delete runs DeleteClusterVaultAccess for cluster as Temporal would.
func (f *clusterVaultFixture) delete(t *testing.T, cluster uuid.UUID) error {
	t.Helper()
	env := (&testsuite.WorkflowTestSuite{}).NewTestActivityEnvironment()
	env.RegisterActivity(f.acts)
	_, err := env.ExecuteActivity(f.acts.DeleteClusterVaultAccess, activities.DeleteClusterVaultAccessInput{ClusterID: cluster})
	return err
}

// agentJWT is the JWT-SVID of the cluster-scoped agent on node of cluster, for the agent audience.
func (f *clusterVaultFixture) agentJWT(t *testing.T, cluster, node uuid.UUID) string {
	t.Helper()
	jwt, err := f.jwks.Sign(oidc.TokenSpec{
		Audience: []string{"nvke:pki:agent"},
		Claims:   map[string]any{"sub": spiffe.ClusterScopedNodeAgentID(trustDomain, "", cluster, node, false)},
	})
	require.NoError(t, err)
	return jwt
}

// agentClient is the node agent's Vault client for the fixture's namespace.
func (f *clusterVaultFixture) agentClient(t *testing.T) *vault.Client {
	t.Helper()
	c, err := vault.New(vault.Config{Address: f.s.url(), Namespace: "nvke", CAPEM: f.s.caPEM, Timeout: 30 * time.Second})
	require.NoError(t, err)
	return c
}

// csrPEM is a fresh CSR for a cluster CA.
func csrPEM(t *testing.T, commonName string) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: commonName}}, key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

func TestClusterVaultAccessLifecycle(t *testing.T) {
	f := newClusterVaultFixture(t)
	ctx := context.Background()
	clusterA := f.newCluster(t)
	clusterB := f.newCluster(t)
	node := uuid.New()
	agent := f.agentClient(t)
	ext := clusterA.ExternalPKI

	// Ensure is safe to rerun: the controller cannot read what it wrote, so it writes it whole again.
	for range 2 {
		require.NoError(t, f.ensure(t, clusterA.ID))
	}
	require.NoError(t, f.ensure(t, clusterB.ID))

	role := f.s.do(t, f.s.rootToken, "nvke", http.MethodGet, "auth/nvke-jwt/role/"+ext.VaultRole, nil)
	require.Equal(t, http.StatusOK, role.status, string(role.raw))
	assert.Equal(t, map[string]any{"sub": "spiffe://" + trustDomain + "/cp-node-agent/cluster/" + clusterA.ID.String() + "/bm/*"}, role.data["bound_claims"])
	assert.Equal(t, []any{ext.VaultPolicy}, role.data["token_policies"])
	assert.Equal(t, true, role.data["token_no_default_policy"])

	t.Run("an agent of the cluster signs its CA", func(t *testing.T) {
		token, err := agent.Login(ctx, "nvke-jwt", ext.VaultRole, f.agentJWT(t, clusterA.ID, node))
		require.NoError(t, err)
		commonName := clusterA.ID.String() + "-kubernetes-ca"
		raw, err := agent.SignIntermediate(ctx, token, vault.SignRequest{
			PKIMount: ext.PKIMount, IssuerRef: ext.RootIssuerID, CSRPEM: csrPEM(t, commonName), CommonName: commonName, TTL: time.Duration(ext.CATTLSeconds) * time.Second,
		})
		require.NoError(t, err)
		signed, err := vault.ParseSignResponse(raw)
		require.NoError(t, err)
		block, _ := pem.Decode([]byte(signed.CertificatePEM))
		require.NotNil(t, block)
		cert, err := x509.ParseCertificate(block.Bytes)
		require.NoError(t, err)
		assert.Equal(t, commonName, cert.Subject.CommonName)
		assert.True(t, cert.IsCA)

		// The token signs and does nothing else: not even through another issuer reference.
		denied := f.s.do(t, token, "nvke", http.MethodPut, "sys/policies/acl/"+ext.VaultPolicy, map[string]any{"policy": "x"})
		assert.Equal(t, http.StatusForbidden, denied.status, string(denied.raw))
		_, err = agent.SignIntermediate(ctx, token, vault.SignRequest{
			PKIMount: ext.PKIMount, IssuerRef: "nvke-root", CSRPEM: csrPEM(t, commonName), CommonName: commonName, TTL: time.Duration(ext.CATTLSeconds) * time.Second,
		})
		assert.ErrorContains(t, err, "permission denied")
	})

	t.Run("another cluster's agent cannot use the role", func(t *testing.T) {
		_, err := agent.Login(ctx, "nvke-jwt", ext.VaultRole, f.agentJWT(t, clusterB.ID, node))
		var vaultErr *vault.Error
		require.ErrorAs(t, err, &vaultErr)
		assert.Equal(t, http.StatusBadRequest, vaultErr.Status)
	})

	t.Run("a JWT for another audience cannot use the role", func(t *testing.T) {
		jwt, err := f.jwks.Sign(oidc.TokenSpec{
			Audience: []string{"nvke:pki:controller"},
			Claims:   map[string]any{"sub": spiffe.ClusterScopedNodeAgentID(trustDomain, "", clusterA.ID, node, false)},
		})
		require.NoError(t, err)
		_, err = agent.Login(ctx, "nvke-jwt", ext.VaultRole, jwt)
		assert.Error(t, err)
	})

	// Delete removes the role and the policy, and is safe to rerun.
	for range 2 {
		require.NoError(t, f.delete(t, clusterA.ID))
	}
	gone := f.s.do(t, f.s.rootToken, "nvke", http.MethodGet, "auth/nvke-jwt/role/"+ext.VaultRole, nil)
	assert.Equal(t, http.StatusNotFound, gone.status, string(gone.raw))
	gone = f.s.do(t, f.s.rootToken, "nvke", http.MethodGet, "sys/policies/acl/"+ext.VaultPolicy, nil)
	assert.Equal(t, http.StatusNotFound, gone.status, string(gone.raw))
	_, err := agent.Login(ctx, "nvke-jwt", ext.VaultRole, f.agentJWT(t, clusterA.ID, node))
	require.Error(t, err, "the deleted role still logs agents in")

	// The other cluster's role is untouched.
	kept := f.s.do(t, f.s.rootToken, "nvke", http.MethodGet, "auth/nvke-jwt/role/"+clusterB.ExternalPKI.VaultRole, nil)
	assert.Equal(t, http.StatusOK, kept.status, string(kept.raw))
}

// TestClusterVaultAccessRefusedByThePolicy pins that a role the management policy refuses fails the activity for good
// rather than retrying: here, an agent audience setup-vault-pki.sh does not allow.
func TestClusterVaultAccessRefusedByThePolicy(t *testing.T) {
	f := newClusterVaultFixture(t)
	cluster := f.newCluster(t)
	cluster.ExternalPKI.AgentAudience = "site-a:pki:agent"

	err := f.ensure(t, cluster.ID)

	require.ErrorContains(t, err, "permission denied")
	var appErr *temporal.ApplicationError
	require.ErrorAs(t, err, &appErr)
	assert.True(t, appErr.NonRetryable())
}

// TestClusterVaultSigningPolicy checks the signing authorization of a token obtained through its own cluster role.
// Refusing another cluster's login role alone does not constrain the shared issuer's signing endpoint.
func TestClusterVaultSigningPolicy(t *testing.T) {
	f := newClusterVaultFixture(t)
	clusterA, clusterB := f.newCluster(t), f.newCluster(t)
	require.NoError(t, f.ensure(t, clusterA.ID))
	require.NoError(t, f.ensure(t, clusterB.ID))

	for _, pair := range [][2]db.Cluster{{clusterA, clusterB}, {clusterB, clusterA}} {
		own, other := pair[0], pair[1]
		t.Run(own.ID.String(), func(t *testing.T) {
			ext := own.ExternalPKI
			token, err := f.agentClient(t).Login(context.Background(), ext.JWTAuthMount, ext.VaultRole, f.agentJWT(t, own.ID, uuid.New()))
			require.NoError(t, err)
			path := ext.PKIMount + "/issuer/" + ext.RootIssuerID + "/sign-intermediate"
			request := func(commonName string) map[string]any {
				return map[string]any{
					"csr": csrPEM(t, commonName), "common_name": commonName,
					"ttl": fmt.Sprintf("%ds", ext.CATTLSeconds), "format": "pem",
					"max_path_length": "0", "use_csr_values": false,
				}
			}
			for _, label := range []string{"kubernetes", "etcd", "front-proxy"} {
				t.Run("own "+label+" CA", func(t *testing.T) {
					name := own.ID.String() + "-" + label + "-ca"
					resp := f.s.do(t, token, "nvke", http.MethodPost, path, request(name))
					require.Equal(t, http.StatusOK, resp.status, string(resp.raw))
					certPEM, ok := resp.data["certificate"].(string)
					require.True(t, ok)
					block, _ := pem.Decode([]byte(certPEM))
					require.NotNil(t, block)
					cert, err := x509.ParseCertificate(block.Bytes)
					require.NoError(t, err)
					assert.Equal(t, name, cert.Subject.CommonName)
					assert.True(t, cert.MaxPathLenZero)
				})
				t.Run("another cluster's "+label+" CA", func(t *testing.T) {
					resp := f.s.do(t, token, "nvke", http.MethodPost, path, request(other.ID.String()+"-"+label+"-ca"))
					assert.Equal(t, http.StatusForbidden, resp.status, "another cluster's CA name was authorized")
				})
			}
			name := own.ID.String() + "-kubernetes-ca"
			for key, value := range map[string]any{
				"common_name": "unrelated-ca", "ttl": "3600s", "max_path_length": 1,
				"use_csr_values": true, "format": "pem_bundle", "organization": "unrequested",
			} {
				t.Run("changed "+key, func(t *testing.T) {
					body := request(name)
					body[key] = value
					resp := f.s.do(t, token, "nvke", http.MethodPost, path, body)
					assert.Equal(t, http.StatusForbidden, resp.status, "changed %s was authorized", key)
				})
			}
			for _, value := range []any{"1", "-1", 0} {
				t.Run(fmt.Sprintf("path length %v (%T)", value, value), func(t *testing.T) {
					body := request(name)
					body["max_path_length"] = value
					resp := f.s.do(t, token, "nvke", http.MethodPost, path, body)
					assert.Equal(t, http.StatusForbidden, resp.status)
				})
			}
			for _, key := range []string{"csr", "common_name", "ttl", "format", "max_path_length", "use_csr_values"} {
				t.Run("omitted "+key, func(t *testing.T) {
					body := request(name)
					delete(body, key)
					resp := f.s.do(t, token, "nvke", http.MethodPost, path, body)
					assert.Equal(t, http.StatusForbidden, resp.status, "omitted %s passed authorization", key)
				})
			}
		})
	}
}
