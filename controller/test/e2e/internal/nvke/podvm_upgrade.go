// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvke

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/dsx-ai-factory/nvke/controller/api"
)

// PodVMNodeImage returns the name of the node image for a Kubernetes version
// in the image store of the kind host cluster in controller/hack/podvm-kind.
// It is the name that scenario 7 of that folder gives the image of a second
// version: podvm-node:v1.37.0 for 1.37.0.
func PodVMNodeImage(kubernetesVersion string) string {
	return "docker.io/library/podvm-node:v" + strings.TrimPrefix(kubernetesVersion, "v")
}

// podVMUpgradeRequest builds the update that changes the Kubernetes version of
// the control plane of a pod VM cluster. A node of that backend runs the
// version of its node image, so one request names both: the version, and the
// machine template of the control plane with the node image of that version.
// The template is the one of the create request, so only the image changes.
// The request turns node recycling on, as UpgradeClusterControlPlane does.
func podVMUpgradeRequest(version string) (api.UpdateClusterRequest, error) {
	var cfg api.CreateClusterControlPlaneConfig
	if err := json.Unmarshal(podvmControlPlaneConfigJSON, &cfg); err != nil {
		return api.UpdateClusterRequest{}, fmt.Errorf("unmarshaling pod VM control plane config skeleton: %w", err)
	}
	if cfg.Infra == nil {
		return api.UpdateClusterRequest{}, errors.New("pod VM control plane config skeleton is missing infra.machineTemplate")
	}
	template := cfg.Infra.MachineTemplate
	if err := setMapPath(template, PodVMNodeImage(version), capiSpecKey, "template", capiSpecKey, "image"); err != nil {
		return api.UpdateClusterRequest{}, fmt.Errorf("setting the node image of the machine template: %w", err)
	}
	enableRecycling := true
	return api.UpdateClusterRequest{
		ControlPlaneKubernetesVersion: &version,
		EnableCPNodeRecycling:         &enableRecycling,
		ControlPlaneConfig: &api.UpdateClusterControlPlaneConfig{
			Infra: &api.InfraControlPlaneProviderUpdate{MachineTemplate: template},
		},
	}, nil
}

// UpgradePodVMClusterControlPlane is UpgradeClusterControlPlane for a pod VM
// cluster: it requests the Kubernetes version together with the machine
// template that names the node image of that version. The image must be in the
// image store of each node of the host cluster.
func (c *Client) UpgradePodVMClusterControlPlane(ctx context.Context, id openapi_types.UUID, version string) (*api.Cluster, error) {
	req, err := podVMUpgradeRequest(version)
	if err != nil {
		return nil, fmt.Errorf("building the upgrade of cluster %s to %s: %w", id, version, err)
	}
	resp, err := c.api.UpdateClusterWithResponse(ctx, id, req)
	if err != nil {
		return nil, fmt.Errorf("upgrading cluster %s control plane to %s: %w", id, version, err)
	}
	if resp.StatusCode() != 200 || resp.JSON200 == nil {
		return nil, fmt.Errorf("upgrading cluster %s control plane to %s: unexpected status %s: %s", id, version, resp.Status(), resp.Body)
	}
	return resp.JSON200, nil
}
