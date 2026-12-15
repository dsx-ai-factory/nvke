// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nico

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestClient_ValidateNodePoolPayload(t *testing.T) {
	tests := []struct {
		name    string
		nico    db.NicoNodePoolProvider
		wantErr string
	}{
		{
			name: "valid with subnet",
			nico: db.NicoNodePoolProvider{SubnetIDs: []uuid.UUID{uuid.New()}},
		},
		{
			name: "valid with vpc prefix and disk strategy",
			nico: db.NicoNodePoolProvider{
				VpcPrefixIDs:          []uuid.UUID{uuid.New()},
				DiskSelectionStrategy: db.DiskSelectionStrategyLargest,
			},
		},
		{
			name:    "invalid disk selection strategy",
			nico:    db.NicoNodePoolProvider{SubnetIDs: []uuid.UUID{uuid.New()}, DiskSelectionStrategy: "huge"},
			wantErr: `invalid nico.diskSelectionStrategy: "huge"`,
		},
		{
			name:    "neither subnet nor vpc prefix set",
			nico:    db.NicoNodePoolProvider{},
			wantErr: "exactly one of nico.subnetIDs or nico.vpcPrefixIDs must be provided",
		},
		{
			name: "both subnet and vpc prefix set",
			nico: db.NicoNodePoolProvider{
				SubnetIDs:    []uuid.UUID{uuid.New()},
				VpcPrefixIDs: []uuid.UUID{uuid.New()},
			},
			wantErr: "exactly one of nico.subnetIDs or nico.vpcPrefixIDs must be provided",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var nodePool db.NodePool
			nodePool.SetNico(tt.nico)

			err := New().ValidateNodePoolPayload(nodePool)

			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestValidateIpxeScript(t *testing.T) {
	tests := []struct {
		name    string
		script  string
		wantErr string
	}{
		{name: "plain script", script: "#!ipxe\nchain http://images.example.com/boot.efi\n"},
		{name: "CRLF header", script: "#!ipxe\r\nchain http://images.example.com/boot.efi\r\n"},
		{name: "disk selection strategy template", script: "#!ipxe\nset disk-strategy {{ .DiskSelectionStrategy }}\nboot\n"},
		{name: "missing header", script: "chain http://images.example.com/boot.efi\n", wantErr: "must begin with a #!ipxe line of its own"},
		{name: "header not on its own line", script: "#!ipxe boot\n", wantErr: "must begin with a #!ipxe line of its own"},
		{name: "no command", script: "#!ipxe\n \n", wantErr: "must contain a command after the #!ipxe line"},
		{name: "unparsable template", script: "#!ipxe\nset x {{ .DiskSelectionStrategy\n", wantErr: "failed to parse ipxeScript template"},
		{
			name:   "several disk selection strategy references",
			script: "#!ipxe\nset a {{.DiskSelectionStrategy}}\nset b {{- .DiskSelectionStrategy -}}\nboot\n",
		},
		{name: "nested field", script: "#!ipxe\nset x {{ .Disk.Strategy }}\n", wantErr: "may only use plain field references such as {{ .DiskSelectionStrategy }}"},
		{
			name:    "conditional",
			script:  "#!ipxe\n{{ if eq .DiskSelectionStrategy \"largest\" }}set x 1{{ else }}boot{{ end }}\n",
			wantErr: "may only use plain field references such as {{ .DiskSelectionStrategy }}",
		},
		{
			name:    "variables and printf",
			script:  "#!ipxe\n{{ $x := \"aa\" }}{{ $x = printf \"%s%s\" $x $x }}boot\n",
			wantErr: "may only use plain field references such as {{ .DiskSelectionStrategy }}",
		},
		{
			name:    "a function on the field",
			script:  "#!ipxe\nset x {{ printf \"%s\" .DiskSelectionStrategy }}\n",
			wantErr: "may only use plain field references such as {{ .DiskSelectionStrategy }}",
		},
		{
			name:    "a nested template",
			script:  "#!ipxe\n{{ define \"x\" }}boot{{ end }}{{ template \"x\" }}\n",
			wantErr: "may only use plain field references such as {{ .DiskSelectionStrategy }}",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateIpxeScript(tt.script)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestClient_ValidateNodePoolPayload_MissingNicoPayload(t *testing.T) {
	var nodePool db.NodePool
	nodePool.SetCapi(db.CAPINodePoolProvider{})

	err := New().ValidateNodePoolPayload(nodePool)

	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrMissingProviderPayload)
}
