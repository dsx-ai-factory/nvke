// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestClustersExternalPKIColumn(t *testing.T) {
	ctx := context.Background()
	bunDB := newMigratedDatabase(ctx, t)

	pinned := &db.ClusterExternalPKI{
		VaultNamespace: "nvke", JWTAuthMount: "nvke-jwt", PKIMount: "nvke-pki",
		RootIssuerID:   "0b9d2a4e-6c1f-4e8a-9d3b-7f2c5a1e8b40",
		RootCertSHA384: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
		AgentAudience:  "nvke:pki:agent", CATTLSeconds: 43800 * 3600,
		VaultRole: "nvke-cluster-x", VaultPolicy: "nvke-cluster-x",
	}
	withPKI := db.Cluster{ID: uuid.New(), Name: "external-pki", KubernetesVersion: "1.34.2", ProviderType: db.ProviderTypeNico, ExternalPKI: pinned}
	_, err := bunDB.NewInsert().Model(&withPKI).Exec(ctx)
	require.NoError(t, err)
	var got db.Cluster
	require.NoError(t, bunDB.NewSelect().Model(&got).Where("id = ?", withPKI.ID).Scan(ctx))
	assert.Equal(t, pinned, got.ExternalPKI)

	// UpdateCluster neither writes nor drops the pinned value, and reads it back.
	got.ExternalPKI = nil
	updated, err := db.NewDB(bunDB).UpdateCluster(ctx, &got)
	require.NoError(t, err)
	assert.Equal(t, pinned, updated.ExternalPKI)

	without := db.Cluster{ID: uuid.New(), Name: "no-external-pki", KubernetesVersion: "1.34.2", ProviderType: db.ProviderTypeNico}
	_, err = bunDB.NewInsert().Model(&without).Exec(ctx)
	require.NoError(t, err)
	var isNull bool
	require.NoError(t, bunDB.NewRaw("SELECT external_pki IS NULL FROM clusters WHERE id = ?", without.ID).Scan(ctx, &isNull))
	assert.True(t, isNull, "a cluster without external PKI stores SQL NULL")

	for _, value := range []string{`[]`, `null`, `"nvke"`} {
		_, err := bunDB.ExecContext(ctx, "UPDATE clusters SET external_pki = ?::jsonb WHERE id = ?", value, without.ID)
		require.ErrorContains(t, err, "clusters_external_pki_object", "external_pki %s must be refused", value)
	}
}
