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
	// No SPIRE agent, no attestation method.
	if !node.NeedsSpireAgent() {
		node.SpireAttestationMethod = ""
		return
	}
	node.SpireAttestationMethod = db.SpireAttestationMethod(cfg.NodeAgent.SpireAttestationMethod)
	if node.SpireAttestationMethod == "" {
		node.SpireAttestationMethod = db.SpireAttestationMethodTPM
	}
}
