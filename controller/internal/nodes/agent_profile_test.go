// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nodes_test

import (
	"fmt"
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

func TestUnit_PinAgentProfileStoresTPMWithoutASpireAgent(t *testing.T) {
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
		"metadata service gets no SPIRE agent and tpm": {
			cfg:            spiffeCfg,
			settings:       db.NewNodeAgentSettings(db.NodeAgentTokenSourceMetadataService, ""),
			wantSpireAgent: false, wantAttestation: db.SpireAttestationMethodTPM,
			wantTokenSource: db.NodeAgentTokenSourceMetadataService,
		},
		"a site without SPIFFE gets no SPIRE agent and tpm": {
			cfg:            config.Config{NodeAgent: config.NodeAgentConfig{SpireAttestationMethod: config.SpireAttestationMethodTPM}},
			settings:       db.NewNodeAgentSettings(db.NodeAgentTokenSourceTokenExchange, ""),
			wantSpireAgent: false, wantAttestation: db.SpireAttestationMethodTPM,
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

// The nodes table accepts only tpm, joinToken and dsxImds for
// spire_attestation_method (nodes_spire_attestation_method_valid). An empty or
// unknown value passes every check in Go and then fails the insert, which left a
// cluster in Provisioning with no control-plane node. This pins the values
// PinAgentProfile can produce to that set without needing a database.
func TestUnit_PinAgentProfileStoresAMethodTheNodesTableAccepts(t *testing.T) {
	t.Parallel()
	accepted := map[db.SpireAttestationMethod]bool{
		db.SpireAttestationMethodTPM:       true,
		db.SpireAttestationMethodJoinToken: true,
		db.SpireAttestationMethodDSXIMDS:   true,
	}
	configured := []config.SpireAttestationMethod{
		"", config.SpireAttestationMethodTPM, config.SpireAttestationMethodJoinToken, config.SpireAttestationMethodDSXIMDS,
	}
	settings := map[string]*db.NodeAgentSettings{
		"no settings":      nil,
		"token exchange":   db.NewNodeAgentSettings(db.NodeAgentTokenSourceTokenExchange, ""),
		"metadata service": db.NewNodeAgentSettings(db.NodeAgentTokenSourceMetadataService, ""),
	}
	for _, spiffe := range []bool{false, true} {
		for _, method := range configured {
			for name, pool := range settings {
				t.Run(fmt.Sprintf("spiffe=%t method=%q %s", spiffe, method, name), func(t *testing.T) {
					t.Parallel()
					cfg := config.Config{SpiffeEnabled: spiffe, NodeAgent: config.NodeAgentConfig{SpireAttestationMethod: method}}
					var node db.Node
					nodes.PinAgentProfile(&node, cfg, pool)
					require.True(t, accepted[node.SpireAttestationMethod], "stored %q", node.SpireAttestationMethod)
				})
			}
		}
	}
}

func TestUnit_PinAgentIdentity(t *testing.T) {
	t.Parallel()

	externalPKI := &db.ClusterExternalPKI{VaultRole: "nvke-cluster-example"}
	tests := map[string]struct {
		controlPlane bool
		externalPKI  *db.ClusterExternalPKI
		want         bool
	}{
		"control-plane node of an external-PKI cluster is cluster-scoped": {controlPlane: true, externalPKI: externalPKI, want: true},
		"worker of an external-PKI cluster is not":                        {externalPKI: externalPKI},
		"control-plane node of a self-signed cluster is not":              {controlPlane: true},
		"worker of a self-signed cluster is not":                          {},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Set first, so the test sees a false written over it.
			node := db.Node{ControlPlane: tt.controlPlane, AgentIdentityClusterScoped: !tt.want}

			nodes.PinAgentIdentity(&node, &db.Cluster{ExternalPKI: tt.externalPKI})

			require.Equal(t, tt.want, node.AgentIdentityClusterScoped)
		})
	}
}
