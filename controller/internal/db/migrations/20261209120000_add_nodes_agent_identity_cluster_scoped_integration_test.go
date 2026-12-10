// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun/migrate"
)

func TestNodesAgentIdentityClusterScoped(t *testing.T) {
	ctx := t.Context()
	database := newMigratedDatabase(ctx, t)
	assertColumn := func() {
		t.Helper()
		var dataType, nullable, columnDefault string
		require.NoError(t, database.NewRaw(`
			SELECT data_type, is_nullable, column_default FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'nodes' AND column_name = 'agent_identity_cluster_scoped'
		`).Scan(ctx, &dataType, &nullable, &columnDefault))
		require.Equal(t, "boolean", dataType)
		require.Equal(t, "NO", nullable)
		require.Equal(t, "false", columnDefault, "existing nodes keep their identities")
	}
	assertColumn()
	migrator := migrate.NewMigrator(database, migrations)
	for _, migration := range migrations.Sorted() {
		if migration.Name != "20261209120000" {
			continue
		}
		require.NoError(t, migration.Up(ctx, migrator, &migration), "the migration can run again")
		assertColumn()
		return
	}
	t.Fatal("nodes.agent_identity_cluster_scoped migration is not registered")
}
