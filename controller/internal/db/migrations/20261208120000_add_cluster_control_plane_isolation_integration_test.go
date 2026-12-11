// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun/migrate"
)

func TestClustersControlPlaneIsolationColumn(t *testing.T) {
	ctx := t.Context()
	database := newMigratedDatabase(ctx, t)
	assertColumn := func() {
		t.Helper()
		var nullable, columnDefault string
		require.NoError(t, database.NewRaw(`
			SELECT is_nullable, column_default FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'clusters' AND column_name = 'control_plane_isolation'
		`).Scan(ctx, &nullable, &columnDefault))
		require.Equal(t, "NO", nullable)
		require.Contains(t, columnDefault, "'none'")
	}
	assertColumn()
	migrator := migrate.NewMigrator(database, migrations)
	for _, migration := range migrations.Sorted() {
		if migration.Name != "20261208120000" {
			continue
		}
		require.NoError(t, migration.Down(ctx, migrator, &migration))
		var exists bool
		require.NoError(t, database.NewRaw(`
			SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'clusters' AND column_name = 'control_plane_isolation')
		`).Scan(ctx, &exists))
		require.False(t, exists)
		for range 2 {
			require.NoError(t, migration.Up(ctx, migrator, &migration))
			assertColumn()
		}
		return
	}
	t.Fatal("clusters.control_plane_isolation migration is not registered")
}
