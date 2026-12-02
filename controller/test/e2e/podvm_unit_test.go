// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/nvke"
)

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

// TestUnit_PodVMSpecMakesTheExampleRequest holds the values of podvmSpec and
// cli/examples/podvm-cluster.yaml together: the Kubernetes version, the CNI
// version, the reservation and the identifiers of the simulator. The pod VM
// lane sends that file with nvkectl and then runs the "podvm" entry on the
// same host cluster, so the two must ask for the same cluster.
//
// The shape is the one of the example: three control plane nodes, one worker,
// no encryption at the create and node recycling on. The entry differs from
// it in the encryption. The name differs by the time stamp of the builder, and
// the iPXE script is the one of the other simulator backends, which
// internal/nvke checks.
func TestUnit_PodVMSpecMakesTheExampleRequest(t *testing.T) {
	t.Setenv("NKE_E2E_BUNDLE_SERVER_URL", "")
	const exampleName = "podvm-example"

	// The E2E lanes run this package as a compiled binary away from the
	// checkout, as TestUnit_SiteNamespacesCoverTheDeployPath notes, and go test
	// runs every Test in it. Only the checkout-based unit lane has the example
	// to compare. A file that is gone from the checkout fails the test of
	// internal/nvke, which no lane runs as a binary and which has no skip.
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "cli", "examples", "podvm-cluster.yaml"))
	if os.IsNotExist(err) {
		t.Skipf("no podvm-cluster.yaml beside the test binary: %v", err)
	}
	require.NoError(t, err)
	var want api.CreateClusterRequest
	require.NoError(t, yaml.UnmarshalStrict(raw, &want), "the example must hold only fields of the create request")

	spec := podvmSpec(config.Config{}, exampleName, clusterShape{
		controlPlaneConfig: &nvke.ControlPlaneConfigSpec{DesiredCount: 3},
		workerPools:        []nvke.NodePoolSpec{{DesiredNodeCount: 1}},
	})
	spec.EnableCPNodeRecycling = true
	built, err := nvke.BuildCreateRequest(spec)
	require.NoError(t, err)

	encoded, err := json.Marshal(built)
	require.NoError(t, err)
	encoded = bytes.ReplaceAll(encoded, []byte(built.Name), []byte(exampleName))
	var got api.CreateClusterRequest
	require.NoError(t, json.Unmarshal(encoded, &got))
	podvmWorkerMachine(t, got)["ipxeScript"] = podvmWorkerMachine(t, want)["ipxeScript"]

	require.Equal(t, want, got)
}

func TestUnit_PodVMSpecHasNoVIPAndKeepsTheShape(t *testing.T) {
	require.Empty(t, preferredControlPlaneVIP(nvke.BackendPodVM), "the endpoint of a pod VM cluster is its control plane Service")

	spec := podvmSpec(config.Config{}, "unit", clusterShape{
		controlPlaneConfig: &nvke.ControlPlaneConfigSpec{DesiredCount: 3},
		workerPools: []nvke.NodePoolSpec{
			{DesiredNodeCount: 1},
			{Name: "extra", NodeNamePrefix: "x", DesiredNodeCount: 2, SystemReservedMemory: "1Gi"},
		},
		etcdEncrypted: true,
	})

	require.Equal(t, nvke.BackendPodVM, spec.Backend)
	require.True(t, spec.ControlPlane.EtcdEncrypted)
	require.Empty(t, spec.ControlPlane.Pools)
	require.Equal(t, &nvke.ControlPlaneConfigSpec{DesiredCount: 3}, spec.ControlPlane.Config)
	require.Len(t, spec.Workers, 2)
	require.Equal(t, "worker", spec.Workers[0].Name)
	require.Equal(t, podvmSystemReservedMemory, spec.Workers[0].SystemReservedMemory)
	require.Equal(t, "extra", spec.Workers[1].Name)
	require.Equal(t, "1Gi", spec.Workers[1].SystemReservedMemory)
}

// TestUnit_PodVMControlPlaneReservationKeepsTheRequest holds what the entry
// "podvm node pools" says. The memory check of the post ready specs wants one
// reservation for each node, so the entry names the reservation of the control
// plane. The request with that name is the request without it.
func TestUnit_PodVMControlPlaneReservationKeepsTheRequest(t *testing.T) {
	t.Setenv("NKE_E2E_BUNDLE_SERVER_URL", "")

	spec := func(reserved string) nvke.ClusterSpec {
		return podvmSpec(config.Config{}, "unit", clusterShape{
			controlPlaneConfig: &nvke.ControlPlaneConfigSpec{DesiredCount: 3, SystemReservedMemory: reserved},
			workerPools:        []nvke.NodePoolSpec{{DesiredNodeCount: 1}},
		})
	}
	named, plain := spec(podvmSystemReservedMemory), spec("")

	withName, err := nvke.BuildCreateRequest(named)
	require.NoError(t, err)
	without, err := nvke.BuildCreateRequest(plain)
	require.NoError(t, err)
	require.Equal(t, without, withName)

	// 2Gi for Kubernetes and 512Mi for the system, on each node.
	reservation, err := expectedNodeMemoryReservation(named)
	require.NoError(t, err)
	require.Equal(t, int64(2560)<<20, reservation.Value())
	_, err = expectedNodeMemoryReservation(plain)
	require.Error(t, err, "the check takes no cluster whose control plane names no reservation")
}

func TestUnit_PodVMMultiPodCIDRSpecHasTwoPodRanges(t *testing.T) {
	t.Setenv("NKE_E2E_BUNDLE_SERVER_URL", "")

	spec := podvmMultiPodCIDRSpec(config.Config{}, "unit", clusterShape{
		controlPlaneConfig: &nvke.ControlPlaneConfigSpec{DesiredCount: 3},
		workerPools:        []nvke.NodePoolSpec{{DesiredNodeCount: 1}},
	})

	require.Equal(t, nvke.BackendPodVM, spec.Backend)
	require.Equal(t, "unit-mpc", spec.Name)
	require.NotNil(t, spec.Network)
	require.Equal(t, []string{"10.250.0.0/23", "10.252.0.0/22"}, spec.Network.ExpectedPodCIDRs)

	// The request carries both ranges, and they replace the ranges of the
	// skeleton, which are those of the example.
	built, err := nvke.BuildCreateRequest(spec)
	require.NoError(t, err)
	require.NotNil(t, built.Network)
	require.Equal(t, nicoVMSMultiPodCIDR, built.Network.PodCIDR)
	require.Equal(t, nicoVMSMultiPodServiceCIDR, built.Network.ServiceCIDR)
}
