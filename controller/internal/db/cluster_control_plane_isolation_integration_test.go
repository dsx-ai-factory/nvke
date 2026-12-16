// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package db_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestClusterControlPlaneIsolationIsFixedAtCreate(t *testing.T) {
	ctx := t.Context()
	queries := db.NewDB(newMigratedPostgres(ctx, t))

	tests := []struct {
		name   string
		create db.ControlPlaneIsolation
		update db.ControlPlaneIsolation
		want   db.ControlPlaneIsolation
	}{
		{"unset is stored as none", "", db.ControlPlaneIsolationIsolated, db.ControlPlaneIsolationNone},
		{"isolated survives an update that clears it", db.ControlPlaneIsolationIsolated, db.ControlPlaneIsolationNone, db.ControlPlaneIsolationIsolated},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cluster := newValidCluster()
			cluster.ControlPlaneIsolation = tt.create
			created, err := queries.CreateCluster(ctx, &cluster)
			require.NoError(t, err)

			stored, err := queries.GetCluster(ctx, created.ID)
			require.NoError(t, err)
			require.Equal(t, tt.want, stored.ControlPlaneIsolation)

			stored.ControlPlaneIsolation = tt.update
			updated, err := queries.UpdateCluster(ctx, &stored)
			require.NoError(t, err)
			require.Equal(t, tt.want, updated.ControlPlaneIsolation, "UpdateCluster returns the stored value")

			reread, err := queries.GetCluster(ctx, created.ID)
			require.NoError(t, err)
			require.Equal(t, tt.want, reread.ControlPlaneIsolation)
		})
	}
}
