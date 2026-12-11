// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"
)

//nolint:gochecknoinits // this is the typical way to register bun migrations
func init() {
	migrations.MustRegister(func(ctx context.Context, db *bun.DB) error {
		if _, err := db.ExecContext(ctx, `ALTER TABLE clusters ADD COLUMN IF NOT EXISTS control_plane_isolation text NOT NULL DEFAULT 'none'`); err != nil {
			return fmt.Errorf("add clusters.control_plane_isolation: %w", err)
		}
		return nil
	}, func(ctx context.Context, db *bun.DB) error {
		if _, err := db.ExecContext(ctx, `ALTER TABLE clusters DROP COLUMN IF EXISTS control_plane_isolation`); err != nil {
			return fmt.Errorf("drop clusters.control_plane_isolation: %w", err)
		}
		return nil
	})
}
