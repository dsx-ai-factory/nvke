// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllerconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

// testPKIConfig is an enabled pki section. NewClusterExternalPKI copies it
// without validating it, which Load does.
func testPKIConfig() *controllerconfig.PKIConfig {
	return &controllerconfig.PKIConfig{
		Enabled: true,
		Vault: controllerconfig.PKIVaultConfig{
			Address:      "https://vault.example.com:8200",
			Namespace:    "nvke",
			JWTAuthMount: "nvke-jwt",
			PKIMount:     "nvke-pki",
		},
		RootIssuerID:   "0b9d2a4e-6c1f-4e8a-9d3b-7f2c5a1e8b40",
		RootCertSHA384: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		AgentAudience:  "nvke:pki:agent",
		CATTL:          metav1.Duration{Duration: 43800 * time.Hour},
	}
}

// spiffeNodeAgentProfile is a deployment whose nodes run a SPIRE agent unless
// their pool takes its token from the metadata service, which it allows.
func spiffeNodeAgentProfile() db.Node {
	return db.Node{
		SpiffeEnabled:                true,
		SpireAttestationMethod:       db.SpireAttestationMethodTPM,
		NodeAgentExternalMTLSEnabled: true,
		NodeAgentTLSJWTEnabled:       true,
	}
}

func TestCreateClusterCertificateAuthorities(t *testing.T) {
	tests := []struct {
		name    string
		ca      *api.CertificateAuthorities
		pki     *controllerconfig.PKIConfig
		profile db.Node
		cpAuth  *api.NodeAgentAuthentication
		// wantMessage set expects a 400 with it, and no transaction.
		wantMessage string
		wantSigner  api.CertificateAuthoritySigner
	}{
		{
			name:       "omitted is self-signed",
			pki:        testPKIConfig(),
			profile:    spiffeNodeAgentProfile(),
			wantSigner: api.CertificateAuthoritySignerSelfSigned,
		},
		{
			name:       "selfSigned is self-signed",
			ca:         &api.CertificateAuthorities{Signer: api.CertificateAuthoritySignerSelfSigned},
			pki:        testPKIConfig(),
			profile:    spiffeNodeAgentProfile(),
			wantSigner: api.CertificateAuthoritySignerSelfSigned,
		},
		{
			name:       "selfSigned needs no pki section",
			ca:         &api.CertificateAuthorities{Signer: api.CertificateAuthoritySignerSelfSigned},
			profile:    spiffeNodeAgentProfile(),
			wantSigner: api.CertificateAuthoritySignerSelfSigned,
		},
		{
			name:        "vault without a pki section is refused",
			ca:          &api.CertificateAuthorities{Signer: api.CertificateAuthoritySignerVault},
			profile:     spiffeNodeAgentProfile(),
			wantMessage: "certificateAuthorities.signer vault is not enabled on this controller deployment (pki.enabled)",
		},
		{
			name:        "vault with pki disabled is refused",
			ca:          &api.CertificateAuthorities{Signer: api.CertificateAuthoritySignerVault},
			pki:         &controllerconfig.PKIConfig{},
			profile:     spiffeNodeAgentProfile(),
			wantMessage: "certificateAuthorities.signer vault is not enabled on this controller deployment (pki.enabled)",
		},
		{
			name:        "vault without SPIFFE is refused",
			ca:          &api.CertificateAuthorities{Signer: api.CertificateAuthoritySignerVault},
			pki:         testPKIConfig(),
			profile:     db.Node{SpireAttestationMethod: db.SpireAttestationMethodTPM},
			wantMessage: "certificateAuthorities.signer vault requires SPIFFE on this controller deployment (spire.spiffeEnabled)",
		},
		{
			name:        "vault with a metadata-service control plane is refused",
			ca:          &api.CertificateAuthorities{Signer: api.CertificateAuthoritySignerVault},
			pki:         testPKIConfig(),
			profile:     spiffeNodeAgentProfile(),
			cpAuth:      nodeAgentMetadataServiceAPI(nil),
			wantMessage: db.ErrClusterScopedIdentityRequiresSpireAgent.Error(),
		},
		{
			name:        "an unknown signer is refused",
			ca:          &api.CertificateAuthorities{Signer: "acme"},
			pki:         testPKIConfig(),
			profile:     spiffeNodeAgentProfile(),
			wantMessage: `invalid certificateAuthorities.signer "acme", valid signers: selfSigned, vault`,
		},
		{
			name:       "vault with pki enabled pins external PKI",
			ca:         &api.CertificateAuthorities{Signer: api.CertificateAuthoritySignerVault},
			pki:        testPKIConfig(),
			profile:    spiffeNodeAgentProfile(),
			wantSigner: api.CertificateAuthoritySignerVault,
		},
		{
			name:       "a metadata-service control plane is fine when self-signed",
			pki:        testPKIConfig(),
			profile:    spiffeNodeAgentProfile(),
			cpAuth:     nodeAgentMetadataServiceAPI(nil),
			wantSigner: api.CertificateAuthoritySignerSelfSigned,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tx := &testutil.MockTx{}
			store := &testutil.MockDB{MockTx: tx}
			svc := NewClusterService(slog.New(slog.DiscardHandler), store, nil, config.TeleportConfig{}, false, nil, false, "")
			svc.pki = tt.pki
			svc.nodeAgentProfile = tt.profile

			req := validForgeCreateClusterRequest()
			req.ControlPlaneConfig = validForgeControlPlaneConfig()
			req.ControlPlaneConfig.DesiredCount = 1
			req.ControlPlaneConfig.Nico.SubnetIDs = []uuid.UUID{uuid.New()}
			if tt.cpAuth != nil {
				req.ControlPlaneConfig.NodeAgentConfig = &api.NodeAgentConfig{Authentication: tt.cpAuth}
			}
			req.CertificateAuthorities = tt.ca

			// The database echoes the row it was given, with an ID when the
			// server left it to the column default.
			var inserted db.Cluster
			createCall := tx.On("CreateCluster", mock.Anything, mock.Anything)
			createCall.Run(func(args mock.Arguments) {
				inserted = *args.Get(1).(*db.Cluster)
				stored := inserted
				if stored.ID == uuid.Nil {
					stored.ID = uuid.New()
				}
				stored.SetNicoProvider(*stored.Nico)
				createCall.ReturnArguments = mock.Arguments{stored, nil}
			}).Return(db.Cluster{}, nil).Maybe()
			tx.On("CreateControlPlaneConfiguration", mock.Anything, mock.Anything).Return(db.ControlPlaneConfiguration{ID: uuid.New()}, nil).Maybe()
			tx.On("UpdateCluster", mock.Anything, mock.Anything).Return(db.Cluster{}, nil).Maybe()
			var provisionInput map[string]interface{}
			tx.On("CreateWorkflowOutboxEntry", mock.Anything, "ProvisionCluster", mock.Anything, mock.Anything).
				Run(func(args mock.Arguments) { provisionInput = args.Get(3).(map[string]interface{}) }).
				Return(db.WorkflowOutbox{}, nil).Maybe()
			store.On("RunInTx", mock.Anything, mock.Anything).Return(nil).Maybe()

			resp, err := svc.CreateCluster(t.Context(), api.CreateClusterRequestObject{Body: req})
			require.NoError(t, err)

			if tt.wantMessage != "" {
				badRequest, ok := resp.(api.CreateCluster400JSONResponse)
				require.True(t, ok, "expected CreateCluster400JSONResponse, got %T", resp)
				assert.Contains(t, badRequest.Message, tt.wantMessage)
				store.AssertNotCalled(t, "RunInTx", mock.Anything, mock.Anything)
				return
			}

			created, ok := resp.(api.CreateCluster201JSONResponse)
			require.True(t, ok, "expected CreateCluster201JSONResponse, got %T %+v", resp, resp)
			require.NotNil(t, created.CertificateAuthorities)
			assert.Equal(t, tt.wantSigner, created.CertificateAuthorities.Signer)
			// ProvisionCluster creates the cluster's Vault role and policy only when told the cluster has external PKI.
			assert.Equal(t, tt.wantSigner == api.CertificateAuthoritySignerVault, provisionInput[externalPKIConst])

			if tt.wantSigner != api.CertificateAuthoritySignerVault {
				assert.Nil(t, inserted.ExternalPKI)
				assert.Equal(t, uuid.Nil, inserted.ID, "a self-signed cluster's ID is left to the database")
				return
			}
			require.NotEqual(t, uuid.Nil, inserted.ID, "the Vault names pinned with the cluster need its ID before insert")
			assert.Equal(t, inserted.ID, created.ID)
			require.NotNil(t, inserted.ExternalPKI)
			want, err := db.NewClusterExternalPKI(*tt.pki, inserted.ID)
			require.NoError(t, err)
			assert.Equal(t, want, inserted.ExternalPKI)
			assert.Equal(t, "nvke-cluster-"+inserted.ID.String(), inserted.ExternalPKI.VaultRole)
		})
	}
}

func TestAPIClusterFromDBEchoesCertificateAuthorities(t *testing.T) {
	adopted := db.ClusterConditions{Adopted: db.NewCondition(true, "Adopted")}
	tests := []struct {
		name    string
		cluster db.Cluster
		want    *api.CertificateAuthorities
	}{
		{
			name:    "no external PKI is self-signed",
			cluster: db.Cluster{},
			want:    &api.CertificateAuthorities{Signer: api.CertificateAuthoritySignerSelfSigned},
		},
		{
			name:    "external PKI is vault",
			cluster: db.Cluster{ExternalPKI: &db.ClusterExternalPKI{VaultRole: "nvke-cluster-example"}},
			want:    &api.CertificateAuthorities{Signer: api.CertificateAuthoritySignerVault},
		},
		{
			name:    "an adopted cluster names no signer",
			cluster: db.Cluster{Conditions: adopted},
			want:    nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := APIClusterFromDB(&tt.cluster)

			assert.Equal(t, tt.want, got.CertificateAuthorities)
		})
	}
}

// TestValidateNodeAgentProfileRefusesAClusterScopedIdentityWithoutASpireAgent
// covers the pools added to a cluster after creation: a legacy control-plane
// pool of an external-PKI cluster must run a SPIRE agent, a worker pool need
// not.
func TestValidateNodeAgentProfileRefusesAClusterScopedIdentityWithoutASpireAgent(t *testing.T) {
	externalPKI := &db.ClusterExternalPKI{VaultRole: "nvke-cluster-example"}
	metadataService := db.NewNodeAgentSettings(db.NodeAgentTokenSourceMetadataService, "")
	tests := []struct {
		name        string
		externalPKI *db.ClusterExternalPKI
		pool        db.NodePool
		wantErr     error
	}{
		{name: "control plane of an external-PKI cluster with a SPIRE agent", externalPKI: externalPKI, pool: db.NodePool{ControlPlane: true}},
		{
			name: "control plane of an external-PKI cluster on the metadata service", externalPKI: externalPKI,
			pool:    db.NodePool{ControlPlane: true, NodeAgent: metadataService},
			wantErr: db.ErrClusterScopedIdentityRequiresSpireAgent,
		},
		{name: "worker of an external-PKI cluster on the metadata service", externalPKI: externalPKI, pool: db.NodePool{NodeAgent: metadataService}},
		{name: "control plane of a self-signed cluster on the metadata service", pool: db.NodePool{ControlPlane: true, NodeAgent: metadataService}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := db.Cluster{ProviderType: db.ProviderTypeCAPI, ExternalPKI: tt.externalPKI}

			err := validateNodeAgentProfile(spiffeNodeAgentProfile(), cluster, tt.pool)

			if tt.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestWithPKIReachesTheClusterService(t *testing.T) {
	pki := testPKIConfig()

	assert.Same(t, pki, NewServerImpl(config.Config{}, slog.New(slog.DiscardHandler), nil, nil, nil, WithPKI(pki)).clusterService.pki)
	assert.Nil(t, NewServerImpl(config.Config{}, slog.New(slog.DiscardHandler), nil, nil, nil).clusterService.pki)
}
