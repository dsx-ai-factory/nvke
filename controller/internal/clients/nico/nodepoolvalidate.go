// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"errors"
	"fmt"
	"strings"
	"text/template"
	"text/template/parse"

	"github.com/google/uuid"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// ValidateNodePoolPayload validates nodePool's NICo payload content: the
// disk selection strategy is a recognized value, and exactly one of
// SubnetIDs or VpcPrefixIDs is set.
func (*Client) ValidateNodePoolPayload(nodePool db.NodePool) error {
	nicoNodePoolProvider, err := nodePool.NicoProvider()
	if err != nil {
		return err
	}
	if err := ValidateDiskSelectionStrategy(nicoNodePoolProvider.DiskSelectionStrategy); err != nil {
		return err
	}
	return ValidateNetworkSelection(nicoNodePoolProvider.SubnetIDs, nicoNodePoolProvider.VpcPrefixIDs, "nico.")
}

// ValidateDiskSelectionStrategy checks s is a recognized disk selection
// strategy value. Exported because update flows validate it against the
// merged node pool without also re-enforcing subnet/VPC-prefix exclusivity,
// which (unlike on create) update is allowed to leave both empty.
func ValidateDiskSelectionStrategy(s db.DiskSelectionStrategy) error {
	switch s {
	case "", db.DiskSelectionStrategySmallest, db.DiskSelectionStrategyLargest:
		return nil
	default:
		return fmt.Errorf("invalid nico.diskSelectionStrategy: %q", s)
	}
}

// ValidateIpxeScript validates an ipxeScript bootstrap input. The script may
// use plain field references such as {{ .DiskSelectionStrategy }} and no other
// template action.
func ValidateIpxeScript(script string) error {
	if !strings.HasPrefix(script, "#!ipxe\n") && !strings.HasPrefix(script, "#!ipxe\r\n") {
		return errors.New("must begin with a #!ipxe line of its own")
	}
	if strings.TrimSpace(strings.ReplaceAll(script, "#!ipxe", "")) == "" {
		return errors.New("must contain a command after the #!ipxe line")
	}
	tmpl, err := template.New("ipxeScript").Parse(script)
	if err != nil {
		return fmt.Errorf("failed to parse ipxeScript template: %w", err)
	}
	// Caller-supplied scripts are rendered in the controller, so actions that
	// can allocate without bound, such as variables and printf, are refused.
	for _, node := range tmpl.Root.Nodes {
		if !isTextOrField(node) {
			return errors.New("may only use plain field references such as {{ .DiskSelectionStrategy }}")
		}
	}
	return nil
}

// isTextOrField reports whether node is plain text or an action that is a
// single field reference.
func isTextOrField(node parse.Node) bool {
	switch n := node.(type) {
	case *parse.TextNode:
		return true
	case *parse.ActionNode:
		if len(n.Pipe.Decl) != 0 || len(n.Pipe.Cmds) != 1 || len(n.Pipe.Cmds[0].Args) != 1 {
			return false
		}
		field, ok := n.Pipe.Cmds[0].Args[0].(*parse.FieldNode)
		return ok && len(field.Ident) == 1
	default:
		return false
	}
}

// ValidateNetworkSelection requires exactly one of subnetIDs or vpcPrefixIDs
// to be set. fieldPrefix names the request field this error maps back to
// (e.g. "nico." or "controlPlaneConfig.nico."). Exported because callers that
// validate subnet/VPC-prefix exclusivity against resolved Forge-site data
// before a full db.NodePool/db.ControlPlaneConfigSpec exists need it
// directly, not just through ValidateNodePoolPayload/
// ValidateControlPlaneConfigPayload.
func ValidateNetworkSelection(subnetIDs, vpcPrefixIDs []uuid.UUID, fieldPrefix string) error {
	hasSubnetIDs := len(subnetIDs) > 0
	hasVpcPrefixIDs := len(vpcPrefixIDs) > 0
	if hasSubnetIDs == hasVpcPrefixIDs {
		return fmt.Errorf("exactly one of %ssubnetIDs or %svpcPrefixIDs must be provided", fieldPrefix, fieldPrefix)
	}
	return nil
}
