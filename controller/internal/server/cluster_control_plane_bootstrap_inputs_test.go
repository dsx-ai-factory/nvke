// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

const controlPlaneIpxeScript = "#!ipxe\nboot\n"

func TestNicoControlPlaneProviderUpdate_EmptyBootstrapListsRoundTrip(t *testing.T) {
	sent := api.NicoControlPlaneProviderUpdate{
		BootstrapFiles:        testutil.PtrTo([]api.CloudInitFile{}),
		PreBootstrapCommands:  testutil.PtrTo([]string{}),
		PostBootstrapCommands: testutil.PtrTo([]string{}),
	}
	body, err := json.Marshal(sent)
	require.NoError(t, err)
	assert.JSONEq(t, `{"bootstrapFiles":[],"preBootstrapCommands":[],"postBootstrapCommands":[]}`, string(body))

	var got api.NicoControlPlaneProviderUpdate
	require.NoError(t, json.Unmarshal(body, &got))
	require.NotNil(t, got.BootstrapFiles)
	require.NotNil(t, got.PreBootstrapCommands)
	require.NotNil(t, got.PostBootstrapCommands)
	assert.Empty(t, *got.BootstrapFiles)
}

func TestValidateCreateForgeControlPlaneConfigFields_ReleaseOrIpxeScript(t *testing.T) {
	files := []api.CloudInitFile{{Path: "/etc/custom.conf", Content: "hello"}}

	tests := []struct {
		name    string
		nico    api.NicoControlPlaneProviderCreate
		wantErr string
	}{
		{name: "release", nico: api.NicoControlPlaneProviderCreate{Release: "ubuntu"}},
		{name: "iPXE script alone", nico: api.NicoControlPlaneProviderCreate{IpxeScript: controlPlaneIpxeScript}},
		{
			name: "iPXE script with bootstrap inputs",
			nico: api.NicoControlPlaneProviderCreate{
				IpxeScript:            controlPlaneIpxeScript,
				BootstrapFiles:        files,
				PreBootstrapCommands:  []string{"echo pre"},
				PostBootstrapCommands: []string{"echo post"},
			},
		},
		{
			name:    "neither",
			nico:    api.NicoControlPlaneProviderCreate{},
			wantErr: "controlPlaneConfig.nico: requires either release or bootstrap inputs (ipxeScript, with optional bootstrapFiles, preBootstrapCommands and postBootstrapCommands)",
		},
		{
			name:    "both",
			nico:    api.NicoControlPlaneProviderCreate{Release: "ubuntu", IpxeScript: controlPlaneIpxeScript},
			wantErr: "controlPlaneConfig.nico: release and bootstrap inputs (ipxeScript, bootstrapFiles, preBootstrapCommands and postBootstrapCommands) are mutually exclusive",
		},
		{
			name:    "bootstrap inputs with a release",
			nico:    api.NicoControlPlaneProviderCreate{Release: "ubuntu", PostBootstrapCommands: []string{"echo post"}},
			wantErr: "controlPlaneConfig.nico: release and bootstrap inputs (ipxeScript, bootstrapFiles, preBootstrapCommands and postBootstrapCommands) are mutually exclusive",
		},
		{
			name:    "bootstrap inputs without an iPXE script",
			nico:    api.NicoControlPlaneProviderCreate{PostBootstrapCommands: []string{"echo post"}},
			wantErr: "controlPlaneConfig.nico: cannot set bootstrapFiles, preBootstrapCommands or postBootstrapCommands without ipxeScript",
		},
		{
			name:    "invalid iPXE script",
			nico:    api.NicoControlPlaneProviderCreate{IpxeScript: "boot\n"},
			wantErr: "controlPlaneConfig.nico: invalid ipxeScript: must begin with a #!ipxe line of its own",
		},
		{
			name: "controller-managed bootstrap file",
			nico: api.NicoControlPlaneProviderCreate{
				IpxeScript:     controlPlaneIpxeScript,
				BootstrapFiles: []api.CloudInitFile{{Path: "/etc/spire-agent/initial-trust-bundle.pem", Content: "x"}},
			},
			wantErr: `controlPlaneConfig.nico: file path "/etc/spire-agent/initial-trust-bundle.pem" is managed by the controller and must not be provided`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			nico := tt.nico
			nico.InstanceTypePreference = []uuid.UUID{uuid.New()}
			err := validateCreateForgeControlPlaneConfigFields(&api.CreateClusterControlPlaneConfig{DesiredCount: 1, Nico: &nico})
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestControlPlaneConfigSpecFromCreateAPI_BootstrapInputs(t *testing.T) {
	owner := "root:root"
	cfg := &api.CreateClusterControlPlaneConfig{
		DesiredCount: 1,
		Nico: &api.NicoControlPlaneProviderCreate{
			InstanceTypePreference: []uuid.UUID{uuid.New()},
			IpxeScript:             controlPlaneIpxeScript,
			BootstrapFiles:         []api.CloudInitFile{{Path: "/etc/custom.conf", Owner: &owner, Content: "hello"}},
			PreBootstrapCommands:   []string{"echo pre"},
			PostBootstrapCommands:  []string{"echo post"},
		},
	}

	spec := controlPlaneConfigSpecFromCreateAPI(cfg, "1.31.0", false, db.ProviderTypeNico)
	require.NotNil(t, spec.Nico)
	assert.Empty(t, spec.Nico.Release)
	assert.Equal(t, controlPlaneIpxeScript, spec.Nico.IpxeScript)
	assert.Equal(t, []db.CloudInitFile{{Path: "/etc/custom.conf", Owner: owner, Content: "hello"}}, spec.Nico.BootstrapFiles)
	assert.Equal(t, []string{"echo pre"}, spec.Nico.PreBootstrapCommands)
	assert.Equal(t, []string{"echo post"}, spec.Nico.PostBootstrapCommands)

	got := apiNicoControlPlaneProviderFromDB(spec.Nico)
	assert.Equal(t, controlPlaneIpxeScript, got.IpxeScript)
	assert.Equal(t, cfg.Nico.BootstrapFiles, got.BootstrapFiles)
	assert.Equal(t, []string{"echo pre"}, got.PreBootstrapCommands)
	assert.Equal(t, []string{"echo post"}, got.PostBootstrapCommands)
}

func TestApplyClusterLevelControlPlaneSpecUpdate_BootstrapInputs(t *testing.T) {
	releaseProvider := db.NicoControlPlaneProvider{
		InstanceTypePreference: []uuid.UUID{uuid.New()},
		Release:                "ubuntu",
	}
	explicitProvider := db.NicoControlPlaneProvider{
		InstanceTypePreference: releaseProvider.InstanceTypePreference,
		IpxeScript:             controlPlaneIpxeScript,
		BootstrapFiles:         []db.CloudInitFile{{Path: "/etc/custom.conf", Content: "hello"}},
		PreBootstrapCommands:   []string{"echo pre"},
		PostBootstrapCommands:  []string{"echo post"},
	}
	release, empty := "ubuntu", ""
	ipxeScript := controlPlaneIpxeScript

	tests := []struct {
		name    string
		current db.NicoControlPlaneProvider
		update  api.NicoControlPlaneProviderUpdate
		want    db.NicoControlPlaneProvider
		wantErr string
	}{
		{
			name:    "switches from a release to bootstrap inputs",
			current: releaseProvider,
			update: api.NicoControlPlaneProviderUpdate{
				Release:              &empty,
				IpxeScript:           &ipxeScript,
				PreBootstrapCommands: &[]string{"echo pre"},
			},
			want: db.NicoControlPlaneProvider{
				InstanceTypePreference: releaseProvider.InstanceTypePreference,
				IpxeScript:             controlPlaneIpxeScript,
				PreBootstrapCommands:   []string{"echo pre"},
			},
		},
		{
			name:    "switches from bootstrap inputs to a release",
			current: explicitProvider,
			update: api.NicoControlPlaneProviderUpdate{
				Release:               &release,
				IpxeScript:            &empty,
				BootstrapFiles:        &[]api.CloudInitFile{},
				PreBootstrapCommands:  &[]string{},
				PostBootstrapCommands: &[]string{},
			},
			want: releaseProvider,
		},
		{
			name:    "replaces one bootstrap input and keeps the rest",
			current: explicitProvider,
			update:  api.NicoControlPlaneProviderUpdate{PostBootstrapCommands: &[]string{"echo updated"}},
			want: db.NicoControlPlaneProvider{
				InstanceTypePreference: explicitProvider.InstanceTypePreference,
				IpxeScript:             controlPlaneIpxeScript,
				BootstrapFiles:         explicitProvider.BootstrapFiles,
				PreBootstrapCommands:   []string{"echo pre"},
				PostBootstrapCommands:  []string{"echo updated"},
			},
		},
		{
			name:    "rejects clearing the release alone",
			current: releaseProvider,
			update:  api.NicoControlPlaneProviderUpdate{Release: &empty},
			wantErr: "controlPlaneConfig.nico: requires either release or bootstrap inputs (ipxeScript, with optional bootstrapFiles, preBootstrapCommands and postBootstrapCommands)",
		},
		{
			name:    "rejects an iPXE script beside a release",
			current: releaseProvider,
			update:  api.NicoControlPlaneProviderUpdate{IpxeScript: &ipxeScript},
			wantErr: "controlPlaneConfig.nico: release and bootstrap inputs (ipxeScript, bootstrapFiles, preBootstrapCommands and postBootstrapCommands) are mutually exclusive",
		},
		{
			name:    "rejects a release that leaves bootstrap inputs behind",
			current: explicitProvider,
			update:  api.NicoControlPlaneProviderUpdate{Release: &release, IpxeScript: &empty},
			wantErr: "controlPlaneConfig.nico: release and bootstrap inputs (ipxeScript, bootstrapFiles, preBootstrapCommands and postBootstrapCommands) are mutually exclusive",
		},
		{
			name:    "rejects bootstrap inputs on a release",
			current: releaseProvider,
			update:  api.NicoControlPlaneProviderUpdate{PreBootstrapCommands: &[]string{"echo pre"}},
			wantErr: "controlPlaneConfig.nico: release and bootstrap inputs (ipxeScript, bootstrapFiles, preBootstrapCommands and postBootstrapCommands) are mutually exclusive",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			svc := clusterService{}
			cluster := &db.Cluster{ID: uuid.New(), ProviderType: db.ProviderTypeNico, ControlPlaneConfig: db.ControlPlaneConfig{DesiredCount: 1}}
			cluster.ControlPlaneConfig.SetNico(tt.current)
			spec := db.ConfigSpecFromFull(cluster.ControlPlaneConfig)
			update := tt.update
			req := &api.UpdateClusterControlPlaneConfig{Nico: &update}

			require.True(t, hasClusterLevelControlPlaneUpdate(req))
			err := svc.applyClusterLevelControlPlaneSpecUpdate(context.Background(), cluster, req, &spec)
			require.NoError(t, err)
			err = validateMergedClusterControlPlaneSpec(*cluster, spec)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			got, err := spec.NicoProvider()
			require.NoError(t, err)
			assert.True(t, db.ControlPlaneConfigSpec{Nico: &tt.want}.Equal(db.ControlPlaneConfigSpec{Nico: &got}), "got %+v, want %+v", got, tt.want)
		})
	}
}
