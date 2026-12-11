// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/uptrace/bun"
)

const (
	backfillLoadBalancerMigration = "20261124120000_backfill_load_balancer"
)

/*
Previously, the API endpoint was stored in the clusters.control_plane_vip column. Now, it is configured in a new
load_balancer field inside control_plane_configurations.config. This migration copies the old value into the new field
and any controller version running this migration will only read the new field.

The old clusters.control_plane_vip column value is kept by this migration and it will continue to be written for new
clusters so that the controller can continue to manage kube-vip for these clusters if a rollback is required.

Up adds a load_balancer to every configuration that does not have one yet, based on control_plane_vip. If
control_plane_vip is set, load_balancer becomes kube_vip with that address. For control_plane_vip = '10.0.0.11':

	config before: {"kubernetes_version": "1.34.2"}
	config after:  {"kubernetes_version": "1.34.2", "load_balancer": {"kube_vip": {"vip": "10.0.0.11"}}}

If control_plane_vip is empty, load_balancer becomes first_machine_ip:

	config before: {"kubernetes_version": "1.34.2"}
	config after:  {"kubernetes_version": "1.34.2", "load_balancer": {"first_machine_ip": {}}}

A configuration that already has a load_balancer, such as external, is not changed.

Down removes the load_balancer that up added and keeps any other one. It decides by comparing load_balancer with
control_plane_vip. If control_plane_vip is set and load_balancer is kube_vip with that same address, it is removed.
For control_plane_vip = '10.0.0.11':

	config before: {"kubernetes_version": "1.34.2", "load_balancer": {"kube_vip": {"vip": "10.0.0.11"}}}
	config after:  {"kubernetes_version": "1.34.2"}

If control_plane_vip is empty and load_balancer is first_machine_ip, it is removed:

	config before: {"kubernetes_version": "1.34.2", "load_balancer": {"first_machine_ip": {}}}
	config after:  {"kubernetes_version": "1.34.2"}

Any other load_balancer is kept, such as external or a kube_vip with a different address.
*/
//nolint:gochecknoinits // Bun registers migrations at package initialization.
func init() {
	migrations.MustRegister(upLoadBalancerMigration, downLoadBalancerMigration)
}

func upLoadBalancerMigration(ctx context.Context, db *bun.DB) error {
	res, err := db.ExecContext(ctx, `
			UPDATE control_plane_configurations AS c
			SET config = jsonb_set(
				c.config,
				'{load_balancer}',
				jsonb_build_object('kube_vip', jsonb_build_object('vip', cl.control_plane_vip::text))
			)
			FROM clusters AS cl
			WHERE c.cluster_id = cl.id
				AND COALESCE(cl.control_plane_vip, '') <> ''
				AND COALESCE(jsonb_typeof(c.config -> 'load_balancer'), '') <> 'object'
		`)
	if err != nil {
		return fmt.Errorf("backfill load_balancer: %w", err)
	}
	rows, _ := res.RowsAffected()
	slog.Info("backfilled load_balancer from clusters.control_plane_vip",
		"migration", backfillLoadBalancerMigration, "configurations", rows)

	res, err = db.ExecContext(ctx, `
			UPDATE control_plane_configurations AS c
			SET config = jsonb_set(c.config, '{load_balancer}', jsonb_build_object('first_machine_ip', jsonb_build_object()))
			FROM clusters AS cl
			WHERE c.cluster_id = cl.id
				AND COALESCE(cl.control_plane_vip, '') = ''
				AND COALESCE(jsonb_typeof(c.config -> 'load_balancer'), '') <> 'object'
		`)
	if err != nil {
		return fmt.Errorf("backfill first_machine_ip load_balancer: %w", err)
	}
	rows, _ = res.RowsAffected()
	slog.Info("backfilled first_machine_ip load_balancer for clusters without control_plane_vip",
		"migration", backfillLoadBalancerMigration, "configurations", rows)
	return nil
}

func downLoadBalancerMigration(ctx context.Context, db *bun.DB) error {
	res, err := db.ExecContext(ctx, `
			UPDATE control_plane_configurations AS c
			SET config = c.config - 'load_balancer'
			FROM clusters AS cl
			WHERE c.cluster_id = cl.id
				AND COALESCE(cl.control_plane_vip, '') <> ''
				AND c.config -> 'load_balancer' =
					jsonb_build_object('kube_vip', jsonb_build_object('vip', cl.control_plane_vip::text))
		`)
	if err != nil {
		return fmt.Errorf("remove backfilled load_balancer: %w", err)
	}
	rows, _ := res.RowsAffected()
	slog.Info("removed backfilled load_balancer from control-plane configurations",
		"migration", backfillLoadBalancerMigration, "configurations", rows)

	res, err = db.ExecContext(ctx, `
			UPDATE control_plane_configurations AS c
			SET config = c.config - 'load_balancer'
			FROM clusters AS cl
			WHERE c.cluster_id = cl.id
				AND COALESCE(cl.control_plane_vip, '') = ''
				AND c.config -> 'load_balancer' = jsonb_build_object('first_machine_ip', jsonb_build_object())
		`)
	if err != nil {
		return fmt.Errorf("remove backfilled first_machine_ip load_balancer: %w", err)
	}
	rows, _ = res.RowsAffected()
	slog.Info("removed backfilled first_machine_ip load_balancer from control-plane configurations",
		"migration", backfillLoadBalancerMigration, "configurations", rows)
	return nil
}
