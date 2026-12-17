// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build integration

package db_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
)

// Nothing in Go enforces the check constraints on the nodes columns
// PinAgentProfile pins, so a value it is free to produce can still fail its
// insert. This inserts what it produces into the migrated schema.
func TestIntegration_PinnedAgentProfileSatisfiesTheNodesTable(t *testing.T) {
	ctx := t.Context()
	database := newMigratedPostgres(ctx, t)

	tests := map[string]struct {
		cfg      config.Config
		settings *db.NodeAgentSettings
	}{
		"SPIFFE with token exchange": {
			cfg:      config.Config{SpiffeEnabled: true, NodeAgent: config.NodeAgentConfig{SpireAttestationMethod: config.SpireAttestationMethodDSXIMDS}},
			settings: db.NewNodeAgentSettings(db.NodeAgentTokenSourceTokenExchange, ""),
		},
		"SPIFFE with the default method": {
			cfg: config.Config{SpiffeEnabled: true},
		},
		"SPIFFE with a metadata service pool": {
			cfg: config.Config{
				SpiffeEnabled: true, NodeAgentExternalMTLSEnabled: true,
				NodeAgent: config.NodeAgentConfig{TLSJWT: config.TLSJWTConfig{Enabled: true}},
			},
			settings: db.NewNodeAgentSettings(db.NodeAgentTokenSourceMetadataService, "http://metadata.example"),
		},
		"a site without SPIFFE": {
			cfg:      config.Config{NodeAgent: config.NodeAgentConfig{SpireAttestationMethod: config.SpireAttestationMethodTPM}},
			settings: db.NewNodeAgentSettings(db.NodeAgentTokenSourceTokenExchange, ""),
		},
		"a site without SPIFFE and a join token default": {
			cfg: config.Config{NodeAgent: config.NodeAgentConfig{SpireAttestationMethod: config.SpireAttestationMethodJoinToken}},
		},
	}
	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			var node db.Node
			nodes.PinAgentProfile(&node, params.cfg, params.settings)
			require.NoError(t, insertPinnedProfile(t, database, node))
		})
	}

	// Accepting the empty method does not make either check inert.
	t.Run("an unknown attestation method is refused", func(t *testing.T) {
		node := db.Node{SpiffeEnabled: true, SpireAttestationMethod: "vtpm"}
		require.ErrorContains(t, insertPinnedProfile(t, database, node), "nodes_spire_attestation_method_valid")
	})

	t.Run("attesting without a SPIFFE transport is refused", func(t *testing.T) {
		node := db.Node{SpireAttestationMethod: db.SpireAttestationMethodJoinToken}
		require.ErrorContains(t, insertPinnedProfile(t, database, node), "nodes_spire_attestation_transport_valid")
	})
}

// insertPinnedProfile inserts one nodes row carrying the node's pinned security
// columns, set explicitly because some have defaults, with a placeholder for every
// other required column and the foreign keys not enforced, and rolls it back.
func insertPinnedProfile(t *testing.T, database *bun.DB, node db.Node) error {
	t.Helper()
	ctx := t.Context()

	rows, err := database.QueryContext(ctx, `SELECT column_name, data_type FROM information_schema.columns
		WHERE table_name = 'nodes' AND ((is_nullable = 'NO' AND column_default IS NULL) OR column_name IN (
			'spire_attestation_method', 'spiffe_enabled', 'node_agent_external_mtls_enabled', 'node_agent_tls_jwt_enabled'
		)) ORDER BY ordinal_position`)
	require.NoError(t, err)
	defer rows.Close()

	var columns, values []string
	for rows.Next() {
		var name, dataType string
		require.NoError(t, rows.Scan(&name, &dataType))
		var value string
		switch {
		case name == "spire_attestation_method":
			value = "'" + string(node.SpireAttestationMethod) + "'"
		case name == "spiffe_enabled":
			value = fmt.Sprint(node.SpiffeEnabled)
		case name == "node_agent_external_mtls_enabled":
			value = fmt.Sprint(node.NodeAgentExternalMTLSEnabled)
		case name == "node_agent_tls_jwt_enabled":
			value = fmt.Sprint(node.NodeAgentTLSJWTEnabled)
		case dataType == "uuid":
			value = "gen_random_uuid()"
		case dataType == "boolean":
			value = "false"
		case strings.Contains(dataType, "int"):
			value = "0"
		case dataType == "jsonb" || dataType == "json":
			value = "'{}'"
		case strings.HasPrefix(dataType, "timestamp"):
			value = "now()"
		default:
			value = "'x'"
		}
		columns = append(columns, `"`+name+`"`)
		values = append(values, value)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())

	tx, err := database.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	// The foreign keys name a cluster and a control-plane configuration this test does not build.
	_, err = tx.ExecContext(ctx, "SET LOCAL session_replication_role = replica")
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO nodes ("+strings.Join(columns, ", ")+") VALUES ("+strings.Join(values, ", ")+")")
	return err
}
