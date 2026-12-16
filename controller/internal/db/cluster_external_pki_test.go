// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package db_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dsx-ai-factory/nvke/controller/internal/controllerconfig"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

const (
	examplePKIClusterID = "6f1c1e8e-2b5a-4f43-9d0e-3c7a1b2d4e5f"
	exampleRootSHA384   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func enabledPKIConfig() controllerconfig.PKIConfig {
	return controllerconfig.PKIConfig{
		Enabled: true,
		Vault: controllerconfig.PKIVaultConfig{
			Address:      "https://vault.example.com:8200",
			Namespace:    "nvke",
			CABundle:     "-----BEGIN CERTIFICATE-----\nexample\n-----END CERTIFICATE-----\n",
			JWTAuthMount: "nvke-jwt",
			PKIMount:     "nvke-pki",
		},
		RootIssuerID:   "0b9d2a4e-6c1f-4e8a-9d3b-7f2c5a1e8b40",
		RootCertSHA384: exampleRootSHA384,
		AgentAudience:  "nvke:pki:agent",
		CATTL:          metav1.Duration{Duration: 43800 * time.Hour},
	}
}

func examplePinnedPKI() *db.ClusterExternalPKI {
	return &db.ClusterExternalPKI{
		VaultNamespace: "nvke",
		JWTAuthMount:   "nvke-jwt",
		PKIMount:       "nvke-pki",
		RootIssuerID:   "0b9d2a4e-6c1f-4e8a-9d3b-7f2c5a1e8b40",
		RootCertSHA384: exampleRootSHA384,
		AgentAudience:  "nvke:pki:agent",
		CATTLSeconds:   43800 * 3600,
		VaultRole:      "nvke-cluster-" + examplePKIClusterID,
		VaultPolicy:    "nvke-cluster-" + examplePKIClusterID,
	}
}

func TestNewClusterExternalPKI(t *testing.T) {
	t.Parallel()

	clusterID := uuid.MustParse(examplePKIClusterID)
	upper := enabledPKIConfig()
	upper.RootCertSHA384 = "0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF"
	movedVault := enabledPKIConfig()
	movedVault.Vault.Address = "https://vault-2.example.com"
	movedVault.Vault.CABundle = ""

	tests := []struct {
		name      string
		pki       controllerconfig.PKIConfig
		clusterID uuid.UUID
		want      *db.ClusterExternalPKI
		wantErr   string
	}{
		{name: "off pins nothing", pki: controllerconfig.PKIConfig{}, clusterID: clusterID, want: nil},
		{name: "off pins nothing even when filled in", pki: func() controllerconfig.PKIConfig {
			p := enabledPKIConfig()
			p.Enabled = false
			return p
		}(), clusterID: clusterID, want: nil},
		{name: "on pins trust and names", pki: enabledPKIConfig(), clusterID: clusterID, want: examplePinnedPKI()},
		{name: "the fingerprint is stored lowercase", pki: upper, clusterID: clusterID, want: examplePinnedPKI()},
		{name: "the Vault address and CA bundle are not pinned", pki: movedVault, clusterID: clusterID, want: examplePinnedPKI()},
		{name: "a cluster without an ID", pki: enabledPKIConfig(), clusterID: uuid.Nil, wantErr: "needs the cluster's ID"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := db.NewClusterExternalPKI(tt.pki, tt.clusterID)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				assert.Nil(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func newExternalPKITestCluster(ctx context.Context, t *testing.T, pinned *db.ClusterExternalPKI) (db.DB, db.Cluster) {
	t.Helper()
	q := db.NewDB(testutil.SetupDB(ctx, t, (*db.Cluster)(nil), (*db.ControlPlaneConfiguration)(nil)))
	cluster := newControlPlaneConfigTestCluster()
	cluster.ExternalPKI = pinned
	created, err := q.CreateCluster(ctx, &cluster)
	require.NoError(t, err)
	return q, created
}

func TestClusterExternalPKIAtCreation(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name   string
		pinned *db.ClusterExternalPKI
	}{
		{name: "none pinned stays nil", pinned: nil},
		{name: "pinned reads back as created", pinned: examplePinnedPKI()},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, cluster := newExternalPKITestCluster(ctx, t, tt.pinned)
			got, err := q.GetCluster(ctx, cluster.ID)
			require.NoError(t, err)
			assert.Equal(t, tt.pinned, got.ExternalPKI)
		})
	}
}

func TestUpdateClusterKeepsPinnedExternalPKI(t *testing.T) {
	ctx := context.Background()
	other := examplePinnedPKI()
	other.RootIssuerID = "11111111-2222-3333-4444-555555555555"
	tests := []struct {
		name   string
		pinned *db.ClusterExternalPKI
		stale  *db.ClusterExternalPKI
	}{
		{name: "a copy without external PKI", pinned: examplePinnedPKI(), stale: nil},
		{name: "a copy holding other settings", pinned: examplePinnedPKI(), stale: other},
		{name: "a cluster without external PKI is not given one", pinned: nil, stale: examplePinnedPKI()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, cluster := newExternalPKITestCluster(ctx, t, tt.pinned)
			stale, err := q.GetCluster(ctx, cluster.ID)
			require.NoError(t, err)

			stale.ExternalPKI = tt.stale
			stale.KubernetesVersion = "1.35"
			updated, err := q.UpdateCluster(ctx, &stale)
			require.NoError(t, err)
			assert.Equal(t, tt.pinned, updated.ExternalPKI)

			got, err := q.GetCluster(ctx, cluster.ID)
			require.NoError(t, err)
			assert.Equal(t, "1.35", got.KubernetesVersion)
			assert.Equal(t, tt.pinned, got.ExternalPKI)
		})
	}
}
