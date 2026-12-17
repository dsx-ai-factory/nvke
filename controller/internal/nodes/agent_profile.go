// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nodes

import (
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// PinAgentProfile records the deployment settings at node creation, under the
// settings the node's pool selected. Later reconciliation must not reinterpret
// the node using Helm's current defaults.
func PinAgentProfile(node *db.Node, cfg config.Config, settings *db.NodeAgentSettings) {
	node.SpiffeEnabled = cfg.SpiffeEnabled
	node.NodeAgent = db.CloneNodeAgentSettings(settings)
	node.NodeAgentExternalMTLSEnabled = cfg.NodeAgentExternalMTLSEnabled
	node.NodeAgentTLSJWTEnabled = cfg.NodeAgent.TLSJWT.Enabled
	// A node with no SPIRE agent never attests, but its row still carries a
	// method: the nodes table accepts only tpm, joinToken and dsxImds
	// (nodes_spire_attestation_method_valid), so an empty one fails the insert.
	// tpm is what such a node carried before pools could pick a token source, and
	// it is inert without an agent. The machine annotation, not this column, tells
	// a controller that a node runs no agent (see shared.MachineAnnotations).
	if !node.NeedsSpireAgent() {
		node.SpireAttestationMethod = db.SpireAttestationMethodTPM
		return
	}
	node.SpireAttestationMethod = db.SpireAttestationMethod(cfg.NodeAgent.SpireAttestationMethod)
	if node.SpireAttestationMethod == "" {
		node.SpireAttestationMethod = db.SpireAttestationMethodTPM
	}
}

// PinAgentIdentity records at node creation whether the node's agent runs as a
// cluster-scoped identity: it does on a control-plane node of a cluster whose
// CAs the operator's Vault signs, and never on a worker. node.ControlPlane must
// already be set. The flag never changes afterwards, so the identity Vault
// binds cannot move to another cluster.
func PinAgentIdentity(node *db.Node, cluster *db.Cluster) {
	node.AgentIdentityClusterScoped = node.ControlPlane && cluster.ExternalPKI != nil
}
