// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvke

import (
	"bytes"
	"cmp"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/dsx-ai-factory/nvke/controller/api"
)

// podvmExampleName is the name of the cluster in cli/examples/podvm-cluster.yaml.
const podvmExampleName = "podvm-example"

// podvmExampleSpec is the spec that makes the request of
// cli/examples/podvm-cluster.yaml. The identifiers are the seeds of the NICo
// simulator, as that file names them.
func podvmExampleSpec() ClusterSpec {
	return ClusterSpec{
		Name:                  podvmExampleName,
		Backend:               BackendPodVM,
		KubernetesVersion:     "1.36.4",
		CNIPlugin:             "ovn-kubernetes",
		CNIVersion:            "2.4.2",
		SiteID:                "00000000-0000-0000-0000-000000000001",
		VpcID:                 "00000000-0000-0000-0000-000000000002",
		EnableCPNodeRecycling: true,
		ControlPlane:          ControlPlane{Config: &ControlPlaneConfigSpec{DesiredCount: 3}},
		Workers: []NodePoolSpec{{
			Name:                 "worker",
			NodeNamePrefix:       "w",
			DesiredNodeCount:     1,
			SystemReservedMemory: "512Mi",
			InstanceTypeID:       "00000000-0000-0000-0000-000000000005",
			SubnetIDs:            []string{"00000000-0000-0000-0000-000000000003"},
			SSHKeyGroupIDs:       []string{"00000000-0000-0000-0000-000000000004"},
		}},
	}
}

// podvmWorkerMachine returns the machine spec in the template of the one
// worker pool of req.
func podvmWorkerMachine(t *testing.T, req api.CreateClusterRequest) map[string]any {
	t.Helper()
	require.NotNil(t, req.NodePools)
	require.Len(t, *req.NodePools, 1)
	pool := (*req.NodePools)[0]
	require.NotNil(t, pool.Infra)
	node := pool.Infra.MachineTemplate
	for _, key := range []string{"spec", "template", "spec"} {
		next, ok := node[key].(map[string]any)
		require.True(t, ok, "the machine template has no object %q", key)
		node = next
	}
	return node
}

// TestUnit_PodVMRequestIsTheExampleRequest holds the builder and
// cli/examples/podvm-cluster.yaml together. That file is the request of the
// kind host cluster in controller/hack/podvm-kind, which a person and the
// pod VM lane send with nvkectl. The specs of this suite must create the same
// cluster, so a change to one of the two fails here until the other follows.
//
// Two things differ, and the test names both: the builder adds a time stamp to
// the name, and its iPXE script is the one of the other simulator backends,
// which no container boots.
func TestUnit_PodVMRequestIsTheExampleRequest(t *testing.T) {
	t.Setenv("NKE_E2E_BUNDLE_SERVER_URL", "")

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "cli", "examples", "podvm-cluster.yaml"))
	require.NoError(t, err)
	var want api.CreateClusterRequest
	require.NoError(t, yaml.UnmarshalStrict(raw, &want), "the example must hold only fields of the create request")

	built, err := BuildCreateRequest(podvmExampleSpec())
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(built.Name, podvmExampleName+"-"), "the builder adds a time stamp to the name, got %q", built.Name)

	// Through JSON, as the controller API gets it, and with the name of the example
	// in each place that carries the name: the cluster, the PodVMCluster and
	// the machine template of the worker pool.
	encoded, err := json.Marshal(built)
	require.NoError(t, err)
	encoded = bytes.ReplaceAll(encoded, []byte(built.Name), []byte(podvmExampleName))
	var got api.CreateClusterRequest
	require.NoError(t, json.Unmarshal(encoded, &got))

	gotMachine, wantMachine := podvmWorkerMachine(t, got), podvmWorkerMachine(t, want)
	require.Equal(t, containerNodePayloads(false).IPXEScript, gotMachine["ipxeScript"])
	gotMachine["ipxeScript"] = wantMachine["ipxeScript"]

	require.Equal(t, want, got)
}

func TestUnit_PodVMRequestTakesTheValuesOfTheSpec(t *testing.T) {
	t.Setenv("NKE_E2E_BUNDLE_SERVER_URL", "")

	maxSurge := 0
	spec := podvmExampleSpec()
	spec.ControlPlane.EtcdEncrypted = true
	spec.ControlPlane.Config = &ControlPlaneConfigSpec{
		DesiredCount:         1,
		MaxSurge:             &maxSurge,
		SystemReservedMemory: "1Gi",
		NodeLabels:           map[string]string{"example.com/role": "control-plane"},
	}
	spec.Network = &ClusterNetworkSpec{PodCIDR: "10.250.0.0/23,10.252.0.0/22", ServiceCIDR: "10.130.0.0/16"}
	spec.Workers = nil

	req, err := buildPodVMRequest(spec)
	require.NoError(t, err)

	require.True(t, req.EtcdEncrypted)
	require.Empty(t, req.ControlPlaneVIP)
	require.NotNil(t, req.ControlPlaneEndpoint, "the endpoint of the control plane Service stays")
	require.NotNil(t, req.Network)
	require.Equal(t, "10.250.0.0/23,10.252.0.0/22", req.Network.PodCIDR)
	require.Equal(t, "10.130.0.0/16", req.Network.ServiceCIDR)
	require.NotNil(t, req.NodePools)
	require.Empty(t, *req.NodePools)

	require.NotNil(t, req.ControlPlaneConfig)
	require.Equal(t, 1, req.ControlPlaneConfig.DesiredCount)
	require.Equal(t, &maxSurge, req.ControlPlaneConfig.MaxSurge)
	require.Equal(t, "1Gi", req.ControlPlaneConfig.SystemReservedMemory)
	require.Equal(t, map[string]string{"example.com/role": "control-plane"}, req.ControlPlaneConfig.NodeLabels)
	require.Equal(t, "PodVMMachineTemplate", req.ControlPlaneConfig.Infra.MachineTemplate["kind"])
}

func TestUnit_PodVMRequestRefusesWhatAPodVMClusterCannotHave(t *testing.T) {
	tests := []struct {
		name   string
		change func(*ClusterSpec)
		want   string
	}{
		{
			name:   "no cluster-level control plane config",
			change: func(spec *ClusterSpec) { spec.ControlPlane.Config = nil },
			want:   "needs a cluster-level control plane config",
		},
		{
			name:   "a control plane node pool",
			change: func(spec *ClusterSpec) { spec.ControlPlane.Pools = []NodePoolSpec{{Name: "control-plane"}} },
			want:   "takes no control plane node pool",
		},
		{
			name:   "a control plane VIP",
			change: func(spec *ClusterSpec) { spec.ControlPlane.ControlPlaneVIP = "172.31.2.1" },
			want:   "takes no control plane VIP",
		},
		{
			name:   "a site that is no UUID",
			change: func(spec *ClusterSpec) { spec.SiteID = "site" },
			want:   "parsing Nico site ID",
		},
		{
			name:   "a VPC that is no UUID",
			change: func(spec *ClusterSpec) { spec.VpcID = "vpc" },
			want:   "parsing Nico VPC ID",
		},
		{
			name:   "a worker pool with no subnet",
			change: func(spec *ClusterSpec) { spec.Workers[0].SubnetIDs = nil },
			want:   `building node pool "worker"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := podvmExampleSpec()
			tt.change(&spec)

			_, err := BuildCreateRequest(spec)

			require.ErrorContains(t, err, tt.want)
		})
	}
}

// TestUnit_PodVMNodePoolRequestIsThePoolOfTheCreateRequest holds the two paths
// of a worker pool together: the pool that comes with the cluster and the pool
// that a spec adds later. Both must name the site in the machine template,
// because a pod VM cluster has no NicoCluster that names it.
func TestUnit_PodVMNodePoolRequestIsThePoolOfTheCreateRequest(t *testing.T) {
	t.Setenv("NKE_E2E_BUNDLE_SERVER_URL", "")

	spec := podvmExampleSpec()
	built, err := BuildCreateRequest(spec)
	require.NoError(t, err)
	require.NotNil(t, built.NodePools)
	require.Len(t, *built.NodePools, 1)

	clusterID := uuid.New()
	req, err := PodVMNodePoolRequest(clusterID, built.Name, spec.SiteID, spec.VpcID, spec.Workers[0])
	require.NoError(t, err)

	require.Equal(t, nodePoolRequest(clusterID, (*built.NodePools)[0]), req)
	require.Equal(t, clusterID, req.ClusterID)
	require.Equal(t, "worker", req.Name)
	require.Equal(t, 1, req.DesiredNodeCount)
	require.False(t, req.ControlPlane)
	require.Equal(t, spec.SiteID, podvmWorkerMachine(t, built)["siteID"])
}

func TestUnit_PodVMNodePoolRequestRefusesBadIdentifiers(t *testing.T) {
	tests := []struct {
		name   string
		siteID string
		vpcID  string
		change func(*NodePoolSpec)
		want   string
	}{
		{name: "a site that is no UUID", siteID: "site", want: "parsing Nico site ID"},
		{name: "a VPC that is no UUID", vpcID: "vpc", want: "parsing Nico VPC ID"},
		{name: "a pool with no subnet", change: func(pool *NodePoolSpec) { pool.SubnetIDs = nil }, want: "subnet"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := podvmExampleSpec()
			pool := spec.Workers[0]
			if tt.change != nil {
				tt.change(&pool)
			}

			_, err := PodVMNodePoolRequest(uuid.New(), podvmExampleName, cmp.Or(tt.siteID, spec.SiteID), cmp.Or(tt.vpcID, spec.VpcID), pool)

			require.ErrorContains(t, err, tt.want)
		})
	}
}
