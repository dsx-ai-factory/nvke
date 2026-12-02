// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvke

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/dsx-ai-factory/nvke/controller/api"
)

var (
	//go:embed podvm_cluster.json
	podvmClusterJSON []byte
	//go:embed podvm_control_plane_config.json
	podvmControlPlaneConfigJSON []byte
)

// buildPodVMRequest builds the request for a cluster whose control plane nodes
// are Kata pods of cluster-api-provider-podvm and whose workers are containers
// of the NICo simulator. It is the request that cli/examples/podvm-cluster.yaml
// makes, and a unit test holds the two together.
//
// The two skeletons carry what belongs to the host cluster of
// controller/hack/podvm-kind: the address of the control plane Service, the
// pod namespace, the runtime class, the node network, the storage class and
// the node image. The spec gives what a table entry chooses: the name, the
// versions, the counts and the encryption.
//
// The cluster has a PodVMCluster and no NicoCluster. So a worker pool is the
// pool that buildNicoNodePool makes, with the site of the simulator in its
// machine template.
func buildPodVMRequest(spec ClusterSpec) (api.CreateClusterRequest, error) {
	if spec.ControlPlane.Config == nil {
		return api.CreateClusterRequest{}, errors.New("a pod VM cluster needs a cluster-level control plane config")
	}
	if len(spec.ControlPlane.Pools) > 0 {
		return api.CreateClusterRequest{}, errors.New("a pod VM cluster takes no control plane node pool: its control plane nodes are pods")
	}
	if spec.ControlPlane.ControlPlaneVIP != "" {
		return api.CreateClusterRequest{}, errors.New("a pod VM cluster takes no control plane VIP: its endpoint is the control plane Service")
	}
	siteID, err := uuid.Parse(spec.SiteID)
	if err != nil {
		return api.CreateClusterRequest{}, fmt.Errorf("parsing Nico site ID %q: %w", spec.SiteID, err)
	}
	vpcID, err := uuid.Parse(spec.VpcID)
	if err != nil {
		return api.CreateClusterRequest{}, fmt.Errorf("parsing Nico VPC ID %q: %w", spec.VpcID, err)
	}

	var req api.CreateClusterRequest
	if err = json.Unmarshal(podvmClusterJSON, &req); err != nil {
		return api.CreateClusterRequest{}, fmt.Errorf("unmarshaling pod VM cluster skeleton: %w", err)
	}
	req.Name = timestampedName(spec.Name)
	req.ControlPlaneKubernetesVersion = spec.KubernetesVersion
	req.CniPlugin = requestedCNIPlugin(spec.CNIPlugin)
	req.CniVersion = requestedCNIVersion(spec.CNIVersion)
	req.EtcdEncrypted = spec.ControlPlane.EtcdEncrypted
	// The skeleton has a pod range and a Service range that the host cluster
	// does not use. A spec that names its own replaces both.
	applyNetworkConfig(&req, spec.Network)
	if req.Infra == nil {
		return api.CreateClusterRequest{}, errors.New("pod VM cluster skeleton is missing infra.cluster")
	}
	if err = setMapPath(req.Infra.Cluster, req.Name, "metadata", capiNameKey); err != nil {
		return api.CreateClusterRequest{}, fmt.Errorf("setting infra cluster name: %w", err)
	}

	pools := make([]api.NodePoolCreateConfig, 0, len(spec.Workers))
	for _, ps := range orderedPools(spec) {
		pool, poolErr := buildPodVMWorkerPool(req.Name, siteID, vpcID, ps)
		if poolErr != nil {
			return api.CreateClusterRequest{}, fmt.Errorf("building node pool %q: %w", ps.Name, poolErr)
		}
		pools = append(pools, pool)
	}
	req.NodePools = &pools

	cfg, err := buildPodVMControlPlaneConfig(spec)
	if err != nil {
		return api.CreateClusterRequest{}, fmt.Errorf("building control plane config: %w", err)
	}
	req.ControlPlaneConfig = cfg

	return req, nil
}

// buildPodVMWorkerPool builds a pool of simulator workers for a pod VM cluster.
// The machine template names the site, which a NicoCluster names for a
// CAPNICo cluster.
func buildPodVMWorkerPool(clusterName string, siteID, vpcID uuid.UUID, spec NodePoolSpec) (api.NodePoolCreateConfig, error) {
	pool, err := buildNicoNodePool(clusterName, vpcID, spec, containerNodePayloads(spec.ControlPlane))
	if err != nil {
		return api.NodePoolCreateConfig{}, err
	}
	if err = setMapPath(pool.Infra.MachineTemplate, siteID.String(), capiSpecKey, "template", capiSpecKey, "siteID"); err != nil {
		return api.NodePoolCreateConfig{}, fmt.Errorf("setting the site of the machine template: %w", err)
	}
	return pool, nil
}

// PodVMNodePoolRequest builds a standalone create-node-pool request for a pod
// VM cluster from spec, as NicoNodePoolRequest does for the container-backed
// NICo topology. The pool is the one that buildPodVMWorkerPool makes for the
// cluster-create path, with the site in its machine template, so a pool that
// is added later has the shape of the pools that came with the cluster.
func PodVMNodePoolRequest(clusterID uuid.UUID, clusterName, siteID, vpcID string, spec NodePoolSpec) (api.CreateNodePoolRequest, error) {
	site, err := uuid.Parse(siteID)
	if err != nil {
		return api.CreateNodePoolRequest{}, fmt.Errorf("parsing Nico site ID %q: %w", siteID, err)
	}
	vpc, err := uuid.Parse(vpcID)
	if err != nil {
		return api.CreateNodePoolRequest{}, fmt.Errorf("parsing Nico VPC ID %q: %w", vpcID, err)
	}
	pool, err := buildPodVMWorkerPool(clusterName, site, vpc, spec)
	if err != nil {
		return api.CreateNodePoolRequest{}, err
	}
	return nodePoolRequest(clusterID, pool), nil
}

// buildPodVMControlPlaneConfig stamps the embedded control plane skeleton, a
// PodVMMachineTemplate with the node image and the two volumes, with the
// values of the spec. A value that the spec leaves empty keeps the value of
// the skeleton.
func buildPodVMControlPlaneConfig(spec ClusterSpec) (*api.CreateClusterControlPlaneConfig, error) {
	var cfg api.CreateClusterControlPlaneConfig
	if err := json.Unmarshal(podvmControlPlaneConfigJSON, &cfg); err != nil {
		return nil, fmt.Errorf("unmarshaling pod VM control plane config skeleton: %w", err)
	}
	if cfg.Infra == nil {
		return nil, errors.New("pod VM control plane config skeleton is missing infra.machineTemplate")
	}
	cp := spec.ControlPlane.Config
	cfg.DesiredCount = cp.DesiredCount
	if cp.MaxSurge != nil {
		cfg.MaxSurge = cp.MaxSurge
	}
	if cp.SystemReservedMemory != "" {
		cfg.SystemReservedMemory = cp.SystemReservedMemory
	}
	cfg.NodeLabels = cp.NodeLabels
	return &cfg, nil
}
