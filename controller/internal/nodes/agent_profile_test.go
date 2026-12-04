// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nodes_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
)

func TestUnit_PinAgentProfile(t *testing.T) {
	t.Parallel()
	old := config.Config{SpiffeEnabled: true, NodeAgent: config.NodeAgentConfig{SpireAttestationMethod: config.SpireAttestationMethodTPM}}
	newProfile := config.Config{SpiffeEnabled: true, NodeAgentExternalMTLSEnabled: true, NodeAgent: config.NodeAgentConfig{
		SpireAttestationMethod: config.SpireAttestationMethodDSXIMDS,
		TLSJWT:                 config.TLSJWTConfig{Enabled: true},
	}}
	var oldNode, newNode db.Node
	nodes.PinAgentProfile(&oldNode, old, nil)
	nodes.PinAgentProfile(&newNode, newProfile, nil)
	require.Equal(t, db.SpireAttestationMethodTPM, oldNode.SpireAttestationMethod)
	require.False(t, oldNode.NodeAgentExternalMTLSEnabled)
	require.False(t, oldNode.NodeAgentTLSJWTEnabled)
	require.Equal(t, db.SpireAttestationMethodDSXIMDS, newNode.SpireAttestationMethod)
	require.True(t, newNode.NodeAgentExternalMTLSEnabled)
	require.True(t, newNode.NodeAgentTLSJWTEnabled)
	require.NoError(t, oldNode.ValidateSecurityProfile())
	require.NoError(t, newNode.ValidateSecurityProfile())
}

// The attestation method describes how a SPIRE agent proves which machine it
// runs on, so a node that gets no SPIRE agent is pinned without one.
func TestUnit_PinAgentProfileLeavesAttestationEmptyWithoutASpireAgent(t *testing.T) {
	t.Parallel()
	spiffeCfg := config.Config{SpiffeEnabled: true, NodeAgentExternalMTLSEnabled: true, NodeAgent: config.NodeAgentConfig{
		SpireAttestationMethod: config.SpireAttestationMethodTPM,
		TLSJWT:                 config.TLSJWTConfig{Enabled: true},
	}}

	tests := map[string]struct {
		cfg             config.Config
		settings        *db.NodeAgentSettings
		wantTokenSource db.NodeAgentTokenSource
		wantSpireAgent  bool
		wantAttestation db.SpireAttestationMethod
	}{
		"token exchange keeps the deployment's method": {
			cfg:            spiffeCfg,
			settings:       db.NewNodeAgentSettings(db.NodeAgentTokenSourceTokenExchange, ""),
			wantSpireAgent: true, wantAttestation: db.SpireAttestationMethodTPM,
			wantTokenSource: db.NodeAgentTokenSourceTokenExchange,
		},
		// A pool that pinned nothing, which is what the adopt path passes.
		"no settings at all behave as token exchange": {
			cfg:            spiffeCfg,
			wantSpireAgent: true, wantAttestation: db.SpireAttestationMethodTPM,
		},
		"metadata service gets no SPIRE agent and no method": {
			cfg:            spiffeCfg,
			settings:       db.NewNodeAgentSettings(db.NodeAgentTokenSourceMetadataService, ""),
			wantSpireAgent: false, wantAttestation: "",
			wantTokenSource: db.NodeAgentTokenSourceMetadataService,
		},
		"a site without SPIFFE gets no SPIRE agent and no method": {
			cfg:            config.Config{NodeAgent: config.NodeAgentConfig{SpireAttestationMethod: config.SpireAttestationMethodTPM}},
			settings:       db.NewNodeAgentSettings(db.NodeAgentTokenSourceTokenExchange, ""),
			wantSpireAgent: false, wantAttestation: "",
			wantTokenSource: db.NodeAgentTokenSourceTokenExchange,
		},
	}

	for name, params := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var node db.Node
			nodes.PinAgentProfile(&node, params.cfg, params.settings)
			require.Equal(t, params.wantSpireAgent, node.NeedsSpireAgent())
			require.Equal(t, params.wantAttestation, node.SpireAttestationMethod)
			require.Equal(t, params.wantTokenSource, node.NodeAgentTokenSource())
			require.NoError(t, node.ValidateSecurityProfile())
		})
	}
}
