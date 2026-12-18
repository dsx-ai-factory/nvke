// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun/migrate"
)

func TestIsolatedControlPlaneBootstrapMigration(t *testing.T) {
	ctx := t.Context()
	database := newMigratedDatabase(ctx, t)
	assertColumns := func() {
		t.Helper()
		var modeDefault, memberIDDefault string
		require.NoError(t, database.NewRaw(`
			SELECT column_default FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'clusters'
			  AND column_name = 'isolated_control_plane_bootstrap' AND is_nullable = 'NO'
		`).Scan(ctx, &modeDefault))
		require.NoError(t, database.NewRaw(`
			SELECT column_default FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'nodes'
			  AND column_name = 'etcd_member_id' AND is_nullable = 'NO'
		`).Scan(ctx, &memberIDDefault))
		require.Equal(t, "false", modeDefault)
		require.Equal(t, "''::text", memberIDDefault)
	}
	assertColumns()
	migrator := migrate.NewMigrator(database, migrations)
	for _, migration := range migrations.Sorted() {
		if migration.Name == "20261217120000" {
			require.NoError(t, migration.Up(ctx, migrator, &migration))
			assertColumns()
			return
		}
	}
	t.Fatal("isolated control-plane bootstrap migration is not registered")
}
