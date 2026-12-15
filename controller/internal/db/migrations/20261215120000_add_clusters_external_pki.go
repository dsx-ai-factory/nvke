// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"
)

// clusters.external_pki holds the external-PKI settings a cluster was created
// with. NULL means its CAs are not signed by a Vault root, which is every
// cluster created before this column existed.
//
//nolint:gochecknoinits // Bun registers migrations at package initialization.
func init() {
	migrations.MustRegister(func(ctx context.Context, db *bun.DB) error {
		_, err := db.ExecContext(ctx, `
			ALTER TABLE clusters
				ADD COLUMN IF NOT EXISTS external_pki JSONB
				CONSTRAINT clusters_external_pki_object
				CHECK (external_pki IS NULL OR jsonb_typeof(external_pki) = 'object')
		`)
		if err != nil {
			return fmt.Errorf("add clusters.external_pki: %w", err)
		}
		return nil
	}, func(context.Context, *bun.DB) error {
		return fmt.Errorf("down migration not supported")
	})
}
