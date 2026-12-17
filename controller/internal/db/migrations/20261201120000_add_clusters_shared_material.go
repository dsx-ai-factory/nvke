// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"
)

// clusters.shared_material_mode says how a cluster's control-plane nodes get
// the shared CA and service-account keys: legacy (kubeadm --upload-certs) or
// sealed. The default sets every existing cluster to legacy.
//
//nolint:gochecknoinits // Bun registers migrations at package initialization.
func init() {
	migrations.MustRegister(func(ctx context.Context, db *bun.DB) error {
		if _, err := db.ExecContext(ctx, `
			ALTER TABLE clusters
				ADD COLUMN IF NOT EXISTS shared_material_mode text NOT NULL DEFAULT 'legacy'
		`); err != nil {
			return fmt.Errorf("add the clusters shared material mode column: %w", err)
		}
		return nil
	}, func(context.Context, *bun.DB) error {
		return fmt.Errorf("down migration not supported")
	})
}
