// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun/migrate"
)

func TestRemovePersistedConfigProfile_Registration(t *testing.T) {
	migration := persistedConfigProfileMigration(t)
	require.NotNil(t, migration.Up)
	migrator := migrate.NewMigrator(nil, migrations)
	require.ErrorContains(t, migration.Down(t.Context(), migrator, &migration), "rollback not supported")
}

func persistedConfigProfileMigration(t *testing.T) migrate.Migration {
	t.Helper()
	for _, migration := range migrations.Sorted() {
		if migration.Name == "20261228120000" {
			return migration
		}
	}
	t.Fatal("persisted config_profile cleanup migration is not registered")
	return migrate.Migration{}
}
