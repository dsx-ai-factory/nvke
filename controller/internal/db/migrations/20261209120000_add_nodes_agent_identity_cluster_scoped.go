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
		// Existing nodes keep their identities: only nodes created for external-PKI clusters set it.
		const stmt = `ALTER TABLE nodes ADD COLUMN IF NOT EXISTS agent_identity_cluster_scoped boolean NOT NULL DEFAULT false`
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("add nodes.agent_identity_cluster_scoped: %w", err)
		}
		return nil
	}, func(context.Context, *bun.DB) error {
		return fmt.Errorf("down migration not supported")
	})
}
