// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"
)

// Deploy only after old config_profile writers have stopped and the historical
// profile-label backfill has completed. That backfill precedes this migration;
// cleanup must preserve its stored labels, including historical snapshots.
//
// Use JSONB operations instead of decoding provider structs so unknown fields
// survive. Do not limit cleanup to current configurations or merge snapshots
// that become equivalent: existing IDs and references must remain intact.
//
//nolint:gochecknoinits // Bun registers migrations at package initialization.
func init() {
	migrations.MustRegister(removePersistedConfigProfile, func(context.Context, *bun.DB) error {
		return fmt.Errorf("rollback not supported")
	})
}

func removePersistedConfigProfile(ctx context.Context, db *bun.DB) error {
	return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE node_pools
			SET nico = nico - 'config_profile'
			WHERE jsonb_typeof(nico) = 'object'
			  AND jsonb_exists(nico, 'config_profile')
		`); err != nil {
			return fmt.Errorf("remove node_pools.nico config_profile: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE node_sets
			SET nico = nico - 'config_profile'
			WHERE jsonb_typeof(nico) = 'object'
			  AND jsonb_exists(nico, 'config_profile')
		`); err != nil {
			return fmt.Errorf("remove node_sets.nico config_profile: %w", err)
		}
		// The historical provider-payload conversion left the root key behind.
		if _, err := tx.ExecContext(ctx, `
			UPDATE control_plane_configurations
			SET config = config - 'config_profile'
			WHERE jsonb_typeof(config) = 'object'
			  AND jsonb_exists(config, 'config_profile')
		`); err != nil {
			return fmt.Errorf("remove control_plane_configurations.config config_profile: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE control_plane_configurations
			SET config = jsonb_set(config, '{nico}', (config->'nico') - 'config_profile', false)
			WHERE jsonb_typeof(config->'nico') = 'object'
			  AND jsonb_exists(config->'nico', 'config_profile')
		`); err != nil {
			return fmt.Errorf("remove control_plane_configurations.config.nico config_profile: %w", err)
		}
		return nil
	})
}
