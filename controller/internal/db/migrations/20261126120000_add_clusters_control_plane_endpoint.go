// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"
)

// clusters.control_plane_endpoint_type, control_plane_endpoint_host and
// control_plane_endpoint_port hold the API server endpoint that a cluster was
// created with, set through controlPlaneEndpoint on POST /clusters: who
// manages the endpoint, and its resolved host and port. All three are NULL for
// a cluster created without the field. A NULL type also marks each cluster
// created before these columns existed.
//
//nolint:gochecknoinits // Bun registers migrations at package initialization.
func init() {
	migrations.MustRegister(func(ctx context.Context, db *bun.DB) error {
		if _, err := db.ExecContext(ctx, `
			ALTER TABLE clusters
				ADD COLUMN IF NOT EXISTS control_plane_endpoint_type text,
				ADD COLUMN IF NOT EXISTS control_plane_endpoint_host text,
				ADD COLUMN IF NOT EXISTS control_plane_endpoint_port integer
		`); err != nil {
			return fmt.Errorf("add the clusters.control_plane_endpoint columns: %w", err)
		}
		return nil
	}, func(context.Context, *bun.DB) error {
		return fmt.Errorf("down migration not supported")
	})
}
