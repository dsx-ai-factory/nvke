// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package migrations

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun/migrate"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// A cluster from before the column is a legacy cluster. The migration is
// idempotent, and there is no down migration.
func TestClustersSharedMaterialMode(t *testing.T) {
	ctx := t.Context()
	database := newMigratedDatabase(ctx, t)
	_, err := database.ExecContext(ctx, "ALTER TABLE clusters DROP COLUMN shared_material_mode")
	require.NoError(t, err)
	existing := db.Cluster{ID: uuid.New(), Name: "before-relay", KubernetesVersion: "1.34.2", ProviderType: db.ProviderTypeNico}
	existing.SetNicoProvider(db.NicoClusterProvider{VpcID: uuid.New()})
	_, err = database.NewInsert().Model(&existing).ExcludeColumn("shared_material_mode").Exec(ctx)
	require.NoError(t, err)

	migrator := migrate.NewMigrator(database, migrations)
	for _, migration := range migrations.Sorted() {
		if migration.Name != "20261201120000" {
			continue
		}
		for range 2 {
			require.NoError(t, migration.Up(ctx, migrator, &migration))
		}
		var mode db.SharedMaterialMode
		require.NoError(t, database.NewRaw("SELECT shared_material_mode FROM clusters WHERE id = ?", existing.ID).Scan(ctx, &mode))
		require.Equal(t, db.SharedMaterialModeLegacy, mode)

		relay := db.Cluster{ID: uuid.New(), Name: "relay", KubernetesVersion: "1.34.2", ProviderType: db.ProviderTypeNico, SharedMaterialMode: db.SharedMaterialModeSealed}
		relay.SetNicoProvider(db.NicoClusterProvider{VpcID: uuid.New()})
		_, err = database.NewInsert().Model(&relay).Exec(ctx)
		require.NoError(t, err)
		require.NoError(t, database.NewRaw("SELECT shared_material_mode FROM clusters WHERE id = ?", relay.ID).Scan(ctx, &mode))
		require.Equal(t, db.SharedMaterialModeSealed, mode)

		require.Error(t, migration.Down(ctx, migrator, &migration))
		return
	}
	t.Fatal("clusters.shared_material_mode migration is not registered")
}
