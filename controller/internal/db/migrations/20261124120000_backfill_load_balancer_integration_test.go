// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package migrations

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestBackfillLoadBalancer(t *testing.T) {
	ctx := context.Background()
	bunDB := newMigratedDatabase(ctx, t)

	// Created with controlPlaneVIP with two config versions.
	legacy := insertClusterWithConfigVersions(ctx, t, bunDB, "legacy", "10.0.0.10", []string{
		`{"kubernetes_version":"1.34.2"}`,
		`{"kubernetes_version":"1.34.3","system_reserved_memory":"2Gi"}`,
	})

	// Already has the load_balancer field.
	current := insertClusterWithConfigVersions(ctx, t, bunDB, "current", "10.0.0.20", []string{
		`{"load_balancer":{"kube_vip":{"vip":"10.0.0.99"}}}`,
	})

	// Has no VIP so it is backfilled with firstMachineIP.
	none := insertClusterWithConfigVersions(ctx, t, bunDB, "none", "", []string{
		`{"kubernetes_version":"1.34.2"}`,
	})

	// Has an external endpoint with an empty controlPlaneVIP.
	external := insertClusterWithConfigVersions(ctx, t, bunDB, "external", "", []string{
		`{"load_balancer":{"external":{"host":"10.0.0.30"}}}`,
	})

	// Has a VIP in the old column but already has a firstMachineIP load_balancer.
	mismatched := insertClusterWithConfigVersions(ctx, t, bunDB, "mismatched", "10.0.0.40", []string{
		`{"load_balancer":{"first_machine_ip":{}}}`,
	})

	migration := getLoadBalancerBackfillMigration(t)
	migrator := migrate.NewMigrator(bunDB, migrations)

	// Run the up migration to perform the backfill. Executes 2 runs to confirm the migration is idempotent.
	for run := 1; run <= 2; run++ {
		require.NoError(t, migration.Up(ctx, migrator, migration), "run %d", run)

		const backfilled = `{"kube_vip": {"vip": "10.0.0.10"}}`
		assert.JSONEq(t, backfilled, getStoredLoadBalancerJSON(ctx, t, bunDB, legacy[0]), "every version is backfilled")
		assert.JSONEq(t, backfilled, getStoredLoadBalancerJSON(ctx, t, bunDB, legacy[1]), "every version is backfilled")
		assert.JSONEq(t, `{"kube_vip": {"vip": "10.0.0.99"}}`, getStoredLoadBalancerJSON(ctx, t, bunDB, current[0]), "an existing load_balancer is kept")
		assert.JSONEq(t, `{"first_machine_ip": {}}`, getStoredLoadBalancerJSON(ctx, t, bunDB, none[0]), "a cluster with no VIP is given firstMachineIP")
		assert.JSONEq(t, `{"external": {"host": "10.0.0.30"}}`, getStoredLoadBalancerJSON(ctx, t, bunDB, external[0]), "an external endpoint is untouched")
		assert.JSONEq(t, `{"first_machine_ip": {}}`, getStoredLoadBalancerJSON(ctx, t, bunDB, mismatched[0]), "an existing load_balancer is kept even if the column has a VIP")
	}

	// Confirms that the rows can be read by the controller after the migration completes
	for _, configID := range legacy {
		configuration, err := db.NewDB(bunDB).GetControlPlaneConfiguration(ctx, configID)
		require.NoError(t, err)
		assert.Equal(t, "10.0.0.10", configuration.Config.APIEndpoint(), "the controller reads the backfilled address")
		assert.True(t, configuration.Config.HasManagedKubeVIP(), "the backfilled cluster is managed as kube-vip")
	}

	// Run the down migration to revert the backfill.
	require.NoError(t, migration.Down(ctx, migrator, migration))
	assert.Empty(t, getStoredLoadBalancerJSON(ctx, t, bunDB, legacy[0]))
	assert.Empty(t, getStoredLoadBalancerJSON(ctx, t, bunDB, legacy[1]))
	assert.Empty(t, getStoredLoadBalancerJSON(ctx, t, bunDB, none[0]), "the backfilled firstMachineIP is removed")
	assert.JSONEq(t, `{"kube_vip": {"vip": "10.0.0.99"}}`, getStoredLoadBalancerJSON(ctx, t, bunDB, current[0]), "an API-written load_balancer survives down")
	assert.JSONEq(t, `{"external": {"host": "10.0.0.30"}}`, getStoredLoadBalancerJSON(ctx, t, bunDB, external[0]))
	assert.JSONEq(t, `{"first_machine_ip": {}}`, getStoredLoadBalancerJSON(ctx, t, bunDB, mismatched[0]), "down keeps a firstMachineIP load_balancer when the column has a VIP")
}

func insertClusterWithConfigVersions(ctx context.Context, t *testing.T, bunDB *bun.DB, name, vip string, configJSONs []string) []uuid.UUID {
	t.Helper()

	cluster := db.Cluster{
		ID:                    uuid.New(),
		Name:                  name,
		KubernetesVersion:     "1.34.2",
		ProviderType:          db.ProviderTypeNico,
		LegacyControlPlaneVIP: vip,
	}
	cluster.SetNicoProvider(db.NicoClusterProvider{VpcID: uuid.New()})
	_, err := bunDB.NewInsert().Model(&cluster).Exec(ctx)
	require.NoError(t, err)

	configIDs := make([]uuid.UUID, 0, len(configJSONs))
	for _, configJSON := range configJSONs {
		id := uuid.New()
		_, err := bunDB.ExecContext(ctx,
			`INSERT INTO control_plane_configurations (id, cluster_id, config) VALUES (?, ?, ?::jsonb)`, id, cluster.ID, configJSON)
		require.NoError(t, err)
		configIDs = append(configIDs, id)
	}
	return configIDs
}

func getStoredLoadBalancerJSON(ctx context.Context, t *testing.T, bunDB *bun.DB, configID uuid.UUID) string {
	t.Helper()

	var out *string
	require.NoError(t, bunDB.NewRaw(
		`SELECT (config -> 'load_balancer')::text FROM control_plane_configurations WHERE id = ?`, configID).Scan(ctx, &out))
	if out == nil {
		return ""
	}
	return *out
}

func getLoadBalancerBackfillMigration(t *testing.T) *migrate.Migration {
	t.Helper()

	sorted := migrations.Sorted()
	for i := range sorted {
		if sorted[i].Name == "20261124120000" {
			return &sorted[i]
		}
	}
	require.FailNow(t, "the load_balancer backfill is not registered")
	return nil
}
