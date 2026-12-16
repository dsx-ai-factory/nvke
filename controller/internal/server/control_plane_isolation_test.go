// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api"
)

func TestValidateControlPlaneIsolation(t *testing.T) {
	isolated := api.CreateClusterRequestControlPlaneIsolationIsolated
	none := api.CreateClusterRequestControlPlaneIsolationNone
	bogus := api.CreateClusterRequestControlPlaneIsolation("partial")
	tests := []struct {
		name      string
		cni       api.CreateClusterRequestCniPlugin
		isolation *api.CreateClusterRequestControlPlaneIsolation
		afterInit bool
		wantErr   string
	}{
		{name: "omitted"},
		{name: "none", isolation: &none},
		{name: "isolated on the default CNI", isolation: &isolated, afterInit: true},
		{name: "isolated on explicit OVN", cni: api.CreateClusterRequestCniPluginOvnKubernetes, isolation: &isolated, afterInit: true},
		{
			name:      "isolated without post-init CNI is rejected",
			isolation: &isolated,
			wantErr:   "controlPlaneIsolation isolated requires a controller with installCNIAfterInit enabled",
		},
		{
			name:      "isolated on calico is rejected",
			cni:       api.CreateClusterRequestCniPluginCalico,
			isolation: &isolated,
			afterInit: true,
			wantErr:   "controlPlaneIsolation isolated requires cniPlugin ovn-kubernetes, not calico",
		},
		{
			name:      "isolated with no CNI is rejected",
			cni:       api.CreateClusterRequestCniPluginNone,
			isolation: &isolated,
			afterInit: true,
			wantErr:   "controlPlaneIsolation isolated requires cniPlugin ovn-kubernetes, not none",
		},
		{name: "an unknown value is rejected", isolation: &bogus, wantErr: `controlPlaneIsolation must be none or isolated, not "partial"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateControlPlaneIsolation(&api.CreateClusterRequest{
				CniPlugin:             tt.cni,
				ControlPlaneIsolation: tt.isolation,
			}, tt.afterInit)

			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tt.wantErr)
			}
		})
	}
}
