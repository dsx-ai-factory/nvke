// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"
)

//nolint:gochecknoinits // Bun registers migrations at package initialization.
func init() {
	migrations.MustRegister(func(ctx context.Context, db *bun.DB) error {
		return db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			const clusterMode = `ALTER TABLE clusters ADD COLUMN IF NOT EXISTS isolated_control_plane_bootstrap boolean NOT NULL DEFAULT false`
			if _, err := tx.ExecContext(ctx, clusterMode); err != nil {
				return fmt.Errorf("add clusters.isolated_control_plane_bootstrap: %w", err)
			}
			const memberID = `ALTER TABLE nodes ADD COLUMN IF NOT EXISTS etcd_member_id text NOT NULL DEFAULT ''`
			if _, err := tx.ExecContext(ctx, memberID); err != nil {
				return fmt.Errorf("add nodes.etcd_member_id: %w", err)
			}
			return nil
		})
	}, func(context.Context, *bun.DB) error {
		return fmt.Errorf("down migration not supported")
	})
}
