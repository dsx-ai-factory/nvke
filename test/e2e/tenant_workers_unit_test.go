// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/infra"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/infra/dsx"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/infra/forge"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/nvke"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/site"
)

// forgePoolsWithoutMonitoring is a three worker Forge tenant's node pools, its cluster name replaced by CLUSTER.
const forgePoolsWithoutMonitoring = `[{"name":"worker","systemReservedMemory":"16Gi","desiredNodeCount":3,"infra":{"machineTemplate":{"apiVersion":"infrastructure.cluster.x-k8s.io/v1alpha1","kind":"NicoMachineTemplate","metadata":{"name":"CLUSTER-worker-template"},"spec":{"template":{"spec":{"cloudInitInjectHostname":true,"instanceTypeID":"55555555-5555-5555-5555-555555555555","interfaces":[{"subnetID":"33333333-3333-3333-3333-333333333333"}],"ipxeScript":"#!ipxe","sshKeyGroupIDs":["44444444-4444-4444-4444-444444444444"],"vpcID":"22222222-2222-2222-2222-222222222222"}}}},"preKubeadmCommands":["true"]},"nodeNamePrefix":"w"}]`

// capacityRecorder keeps the counts requireRunCapacity asks the provider for.
type capacityRecorder struct {
	infra.Provider
	cpu, workers, monitoring int
}

func (c *capacityRecorder) RequireCapacity(_ context.Context, _ map[string]string, cpu, workers, monitoring int) error {
	c.cpu, c.workers, c.monitoring = cpu, workers, monitoring
	return nil
}

// fakeInstances is a provider whose WaitTerminating calls return waitErrs in turn and then nil.
type fakeInstances struct {
	released   []string
	releaseErr error
	waitErrs   []error
	waits      [][]string
	deadlines  []time.Duration
	releases   int
}

func (f *fakeInstances) WaitTerminating(ctx context.Context, ids []string) error {
	deadline, _ := ctx.Deadline()
	f.waits = append(f.waits, ids)
	f.deadlines = append(f.deadlines, time.Until(deadline))
	if len(f.waitErrs) == 0 {
		return nil
	}
	err := f.waitErrs[0]
	f.waitErrs = f.waitErrs[1:]
	return err
}

func (f *fakeInstances) ReleaseInstances(context.Context, []string) ([]string, error) {
	f.releases++
	return f.released, f.releaseErr
}

// waiterOnly is a provider that can wait for instances but not release them.
type waiterOnly struct{ terminationWaiter }

func TestTenantWorkers(t *testing.T) {
	t.Log("Testing: -e2e.tenant-workers defaults to the one worker the lanes always created")
	require.Equal(t, "1", flag.Lookup("e2e.tenant-workers").DefValue)

	for _, workers := range []int{1, 3} {
		t.Run(strconv.Itoa(workers), func(t *testing.T) {
			t.Log("Testing: the tenant spec carries one worker pool of that many nodes")
			pools, err := tenantWorkerPools(workers, 0, nil)
			require.NoError(t, err)
			require.Len(t, pools, 1)
			require.Equal(t, workers, pools[0].DesiredNodeCount)

			t.Log("Testing: the capacity check asks for the same workers beside the two CPU machines")
			var checker capacityRecorder
			require.NoError(t, requireRunCapacity(t.Context(), &checker, siteStageFull, 1, workers, 0))
			require.Equal(t, 2, checker.cpu)
			require.Equal(t, workers, checker.workers)
		})
	}

	for _, workers := range []int{0, -1} {
		t.Run(strconv.Itoa(workers), func(t *testing.T) {
			t.Log("Testing: a tenant of fewer than one worker is refused before the provider is asked")
			_, err := tenantWorkerPools(workers, 0, nil)
			require.ErrorContains(t, err, "-e2e.tenant-workers")
			var checker capacityRecorder
			require.ErrorContains(t, requireRunCapacity(t.Context(), &checker, siteStageFull, 1, workers, 0), "-e2e.tenant-workers")
			require.Zero(t, checker.cpu, "the provider should not have been asked for capacity")

			t.Log("Testing: a deployment run builds no tenant, so the worker count does not stop it")
			require.NoError(t, requireRunCapacity(t.Context(), &checker, siteStageDeployment, 1, workers, 0))
		})
	}
}

func TestTenantMonitoringWorkers(t *testing.T) {
	t.Log("Testing: -e2e.monitoring-workers defaults to no monitoring node")
	require.Equal(t, "0", flag.Lookup("e2e.monitoring-workers").DefValue)

	forgeSite := forge.Site{
		ID:            "11111111-1111-1111-1111-111111111111",
		VpcID:         "22222222-2222-2222-2222-222222222222",
		SubnetID:      "33333333-3333-3333-3333-333333333333",
		SSHKeyGroupID: "44444444-4444-4444-4444-444444444444",
	}
	cpu := forge.InstanceType{Name: "cpu", ID: "55555555-5555-5555-5555-555555555555"}
	forgePools := func(t *testing.T, pools []nvke.NodePoolSpec) (string, []api.NodePoolCreateConfig) {
		t.Helper()
		payloads := nvke.NodePayloads{IPXEScript: "#!ipxe", PreKubeadmCommands: []string{"true"}}
		req, err := nvke.BuildCreateRequest(nvke.ClusterSpec{
			Name:         "forge-test",
			Backend:      nvke.BackendNicoForge,
			SiteID:       forgeSite.ID,
			VpcID:        forgeSite.VpcID,
			NodePayloads: &nvke.RolePayloads{ControlPlane: payloads, Worker: payloads},
			ControlPlane: nvke.ControlPlane{Config: forgeControlPlaneConfig(&nvke.ControlPlaneConfigSpec{DesiredCount: 1}, forgeSite, cpu)},
			Workers:      forgeNodePoolSpecs(pools, "worker", "w", forgeSite, cpu),
		})
		require.NoError(t, err)
		b, err := json.Marshal(*req.NodePools)
		require.NoError(t, err)
		return strings.ReplaceAll(string(b), req.Name, "CLUSTER"), *req.NodePools
	}

	t.Run("0", func(t *testing.T) {
		t.Log("Doing: building the pools of a three worker tenant with no monitoring node")
		pools, err := tenantWorkerPools(3, 0, nil)
		require.NoError(t, err)

		t.Log("Testing: one worker pool with no labels or taints, as before")
		require.Equal(t, []nvke.NodePoolSpec{{DesiredNodeCount: 3}}, pools)

		t.Log("Testing: the Forge create request sends the node pools it always sent")
		got, _ := forgePools(t, pools)
		require.JSONEq(t, forgePoolsWithoutMonitoring, got)

		t.Log("Testing: the capacity check asks for the site node, the control plane and the three workers")
		var checker capacityRecorder
		require.NoError(t, requireRunCapacity(t.Context(), &checker, siteStageFull, 1, 3, 0))
		require.Equal(t, 2, checker.cpu)
		require.Equal(t, 3, checker.workers)

		t.Log("Testing: the site allowlists no label key")
		require.Nil(t, tenantRoleLabelKeys(0, nil))
	})

	t.Run("0 with kaps-bench recipes", func(t *testing.T) {
		t.Log("Doing: building the pools of a three worker tenant with no monitoring node that runs kaps-bench")
		recipes := []string{"nvke-scale/cluster-density-v2", "nvke-scale/scalability-node-density-cni"}
		pools, err := tenantWorkerPools(3, 0, recipes)
		require.NoError(t, err)

		t.Log("Testing: the one worker pool is labeled workers, and no monitoring pool exists")
		require.Equal(t, []nvke.NodePoolSpec{{DesiredNodeCount: 3, NodeLabels: map[string]string{"node-role.kubernetes.io/worker": ""}}}, pools)

		t.Log("Testing: the site allowlists the worker label key alone")
		require.Equal(t, []string{"node-role.kubernetes.io/worker"}, tenantRoleLabelKeys(0, recipes))
	})

	t.Run("1", func(t *testing.T) {
		t.Log("Doing: building the pools of a three worker tenant with one monitoring node")
		pools, err := tenantWorkerPools(3, 1, nil)
		require.NoError(t, err)

		t.Log("Testing: the workers are labeled workers, and a second pool is labeled and tainted for monitoring")
		require.Equal(t, []nvke.NodePoolSpec{
			{DesiredNodeCount: 3, NodeLabels: map[string]string{"node-role.kubernetes.io/worker": ""}},
			{
				Name:             "monitoring",
				NodeNamePrefix:   "m",
				DesiredNodeCount: 1,
				NodeLabels:       map[string]string{"node-role.kubernetes.io/monitoring": ""},
				NodeTaints:       []api.NodeTaint{{Key: "monitoring", Value: "true", Effect: api.NodeTaintEffectNoSchedule}},
			},
		}, pools)

		t.Log("Testing: the Forge create request carries both pools with their labels and the taint")
		_, sent := forgePools(t, pools)
		require.Len(t, sent, 2)
		require.Equal(t, "worker", sent[0].Name)
		require.Equal(t, "w", sent[0].NodeNamePrefix)
		require.Equal(t, 3, sent[0].DesiredNodeCount)
		require.Equal(t, map[string]string{"node-role.kubernetes.io/worker": ""}, sent[0].NodeLabels)
		require.Empty(t, sent[0].NodeTaints)
		require.Equal(t, "monitoring", sent[1].Name)
		require.Equal(t, "m", sent[1].NodeNamePrefix)
		require.Equal(t, 1, sent[1].DesiredNodeCount)
		require.Equal(t, map[string]string{"node-role.kubernetes.io/monitoring": ""}, sent[1].NodeLabels)
		require.Equal(t, []api.NodeTaint{{Key: "monitoring", Value: "true", Effect: api.NodeTaintEffectNoSchedule}}, sent[1].NodeTaints)

		t.Log("Testing: the DSX pool specs carry the same labels and taint, and only the worker pool takes the default name")
		dsxPools := dsxNodePoolSpecs(pools, "tray-worker", "t", dsx.Site{SSHKeyGroupID: "k", VpcPrefixID: "p"}, dsx.InstanceType{Name: "tray", ID: "tray-type"})
		require.Len(t, dsxPools, 2)
		require.Equal(t, "tray-worker", dsxPools[0].Name)
		require.Equal(t, "monitoring", dsxPools[1].Name)
		require.Equal(t, map[string]string{"node-role.kubernetes.io/worker": ""}, dsxPools[0].NodeLabels)
		require.Empty(t, dsxPools[0].NodeTaints)
		require.Equal(t, map[string]string{"node-role.kubernetes.io/monitoring": ""}, dsxPools[1].NodeLabels)
		require.Equal(t, []api.NodeTaint{{Key: "monitoring", Value: "true", Effect: api.NodeTaintEffectNoSchedule}}, dsxPools[1].NodeTaints)

		t.Log("Testing: the capacity check counts the monitoring node beside the three workers")
		var checker capacityRecorder
		require.NoError(t, requireRunCapacity(t.Context(), &checker, siteStageFull, 1, 3, 1))
		require.Equal(t, 2, checker.cpu)
		require.Equal(t, 3, checker.workers)
		require.Equal(t, 1, checker.monitoring)

		t.Log("Testing: the site allowlists the two node-role label keys the pools carry")
		require.Equal(t, []string{"node-role.kubernetes.io/worker", "node-role.kubernetes.io/monitoring"}, tenantRoleLabelKeys(1, nil))
	})

	t.Run("-1", func(t *testing.T) {
		t.Log("Testing: a negative monitoring count is refused before the provider is asked")
		_, err := tenantWorkerPools(3, -1, nil)
		require.ErrorContains(t, err, "-e2e.monitoring-workers")
		var checker capacityRecorder
		require.ErrorContains(t, requireRunCapacity(t.Context(), &checker, siteStageFull, 1, 3, -1), "-e2e.monitoring-workers")
		require.Zero(t, checker.cpu, "the provider should not have been asked for capacity")
	})
}

func TestTenantControlPlaneNodes(t *testing.T) {
	t.Log("Testing: -e2e.tenant-control-plane-nodes defaults to one control-plane node")
	require.Equal(t, "1", flag.Lookup("e2e.tenant-control-plane-nodes").DefValue)

	t.Log("Testing: the lane's shape keeps one control-plane node, which the DSX tenant takes as it is")
	shape := nicoForgeTenant().shape
	require.Equal(t, 1, shape.controlPlaneConfig.DesiredCount)

	forgeSite := forge.Site{
		ID:            "11111111-1111-1111-1111-111111111111",
		VpcID:         "22222222-2222-2222-2222-222222222222",
		SubnetID:      "33333333-3333-3333-3333-333333333333",
		SSHKeyGroupID: "44444444-4444-4444-4444-444444444444",
	}
	cpu := forge.InstanceType{Name: "cpu", ID: "55555555-5555-5555-5555-555555555555"}

	t.Run("default", func(t *testing.T) {
		t.Log("Doing: building the control plane of a site with no VIP at the default count")
		got, err := forgeControlPlane(shape, forgeSite, cpu, 1)
		require.NoError(t, err)

		t.Log("Testing: it is the lane's one-node control plane with the entry's VIP")
		want := nvke.ControlPlane{
			Config:          forgeControlPlaneConfig(shape.controlPlaneConfig, forgeSite, cpu),
			EtcdEncrypted:   shape.etcdEncrypted,
			ControlPlaneVIP: shape.controlPlaneVIP,
		}
		require.Equal(t, want, got)
		require.Empty(t, got.ControlPlaneVIP)
	})

	t.Run("1 on a site with a VIP", func(t *testing.T) {
		t.Log("Doing: building the control plane of a site that declares a VIP, at the default count")
		withVIP := forgeSite
		withVIP.ControlPlaneVIP = "10.180.12.10"
		got, err := forgeControlPlane(shape, withVIP, cpu, 1)
		require.NoError(t, err)

		t.Log("Testing: one control-plane node takes no site VIP")
		require.Empty(t, got.ControlPlaneVIP)
	})

	t.Run("3 behind the site VIP", func(t *testing.T) {
		t.Log("Doing: building the control plane of a site that declares a VIP, at three nodes")
		withVIP := forgeSite
		withVIP.ControlPlaneVIP = "10.180.12.10"
		got, err := forgeControlPlane(shape, withVIP, cpu, 3)
		require.NoError(t, err)

		t.Log("Testing: the config asks for three nodes and the spec carries the site VIP")
		require.Equal(t, 3, got.Config.DesiredCount)
		require.Equal(t, "10.180.12.10", got.ControlPlaneVIP)

		t.Log("Testing: the lane's shape is left at one node for the next tenant built from it")
		require.Equal(t, 1, shape.controlPlaneConfig.DesiredCount)
	})

	t.Run("an entry VIP before the site VIP", func(t *testing.T) {
		t.Log("Doing: building the control plane of an entry that names its own VIP on a site that declares one")
		entry := shape
		entry.controlPlaneVIP = "10.180.12.20"
		withVIP := forgeSite
		withVIP.ControlPlaneVIP = "10.180.12.10"
		got, err := forgeControlPlane(entry, withVIP, cpu, 3)
		require.NoError(t, err)

		t.Log("Testing: the spec carries the entry's VIP")
		require.Equal(t, "10.180.12.20", got.ControlPlaneVIP)
	})

	for _, controlPlanes := range []int{1, 3} {
		t.Run("capacity "+strconv.Itoa(controlPlanes), func(t *testing.T) {
			t.Log("Testing: the capacity check asks for the site node beside that many control-plane nodes")
			var checker capacityRecorder
			require.NoError(t, requireRunCapacity(t.Context(), &checker, siteStageFull, controlPlanes, 2, 0))
			require.Equal(t, 1+controlPlanes, checker.cpu)
			require.Equal(t, 2, checker.workers)
		})
	}

	for _, controlPlanes := range []int{0, -1} {
		t.Run(strconv.Itoa(controlPlanes), func(t *testing.T) {
			t.Log("Testing: the Forge builder refuses a tenant of fewer than one control-plane node")
			_, err := forgeControlPlane(shape, forgeSite, cpu, controlPlanes)
			require.ErrorContains(t, err, "-e2e.tenant-control-plane-nodes")

			t.Log("Testing: so does the capacity check, before the provider is asked")
			var checker capacityRecorder
			require.ErrorContains(t, requireRunCapacity(t.Context(), &checker, siteStageFull, controlPlanes, 3, 0), "-e2e.tenant-control-plane-nodes")
			require.Zero(t, checker.cpu, "the provider should not have been asked for capacity")
		})
	}
}

func TestControlPlaneVIP(t *testing.T) {
	tests := []struct {
		name          string
		controlPlanes int
		vip           string
		refused       bool
	}{
		{name: "three control-plane nodes on a site with no VIP", controlPlanes: 3, refused: true},
		{name: "three control-plane nodes on a site whose VIP is blank", controlPlanes: 3, vip: "  ", refused: true},
		{name: "three control-plane nodes behind the site VIP", controlPlanes: 3, vip: "10.180.12.10"},
		{name: "one control-plane node on a site with no VIP", controlPlanes: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: checking the count against the site VIP the way the full stage does")
			err := requireControlPlaneVIP(tc.controlPlanes, tc.vip)
			if !tc.refused {
				t.Log("Testing: the run goes ahead")
				require.NoError(t, err)
				return
			}
			t.Log("Testing: the run is refused, naming the flag and the variable")
			require.ErrorContains(t, err, "-e2e.tenant-control-plane-nodes is 3")
			require.ErrorContains(t, err, "FORGE_PERF_CONTROL_PLANE_VIP")
		})
	}
}

func TestControlPlaneNodesOnForge(t *testing.T) {
	tests := []struct {
		name          string
		controlPlanes int
		provider      string
		refused       bool
	}{
		{name: "three control-plane nodes on DSX", controlPlanes: 3, provider: dsx.ProviderName, refused: true},
		{name: "three control-plane nodes on a provider added later", controlPlanes: 3, provider: "some-provider-added-later", refused: true},
		{name: "three control-plane nodes on Forge", controlPlanes: 3, provider: forge.ProviderName},
		{name: "one control-plane node on DSX", controlPlanes: 1, provider: dsx.ProviderName},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: checking the count against the provider the way the full stage does")
			err := requireControlPlaneNodesOnForge(tc.controlPlanes, tc.provider)
			if !tc.refused {
				t.Log("Testing: the run goes ahead")
				require.NoError(t, err)
				return
			}
			t.Log("Testing: the run is refused, naming the count and the provider")
			require.ErrorContains(t, err, "-e2e.tenant-control-plane-nodes is 3")
			require.ErrorContains(t, err, strconv.Quote(tc.provider))
		})
	}
}

func TestTenantProvisionTimeout(t *testing.T) {
	tests := []struct {
		name  string
		nodes int
		want  time.Duration
	}{
		{name: "one control-plane node and one worker", nodes: 2, want: 45 * time.Minute},
		{name: "ten nodes, the largest tenant the 45 minute canary covers", nodes: 10, want: 45 * time.Minute},
		{name: "eleven nodes", nodes: 11, want: 46 * time.Minute},
		{name: "three control-plane nodes, two monitoring and 24 workers", nodes: 29, want: 64 * time.Minute},
		{name: "three control-plane nodes, two monitoring and 50 workers", nodes: 55, want: 90 * time.Minute},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Testing: 45 minutes up to ten nodes, and a minute more for each node above ten")
			require.Equal(t, tc.want, tenantProvisionTimeout(tc.nodes))
		})
	}
}

func TestNoMonitoringWithGPURuntime(t *testing.T) {
	gb200 := map[string]string{infra.CapabilityGPU: "gb200", "ubuntu": "24.04"}
	perf := map[string]string{infra.CapabilityMachineType: infra.MachineTypeCPU, "ubuntu": "24.04"}
	tests := []struct {
		name         string
		gpuRuntime   bool
		capabilities map[string]string
		monitoring   int
		refused      bool
	}{
		{name: "the GPU runtime installs and the tenant asks for a monitoring node", gpuRuntime: true, capabilities: gb200, monitoring: 1, refused: true},
		{name: "the GPU runtime installs on a tenant with no monitoring node", gpuRuntime: true, capabilities: gb200},
		{name: "a monitoring node on a GPU tenant without the GPU runtime", capabilities: gb200, monitoring: 1},
		{name: "the GPU runtime is on for a run with no GPU, as on the perf stream", gpuRuntime: true, capabilities: perf, monitoring: 1},
		{name: "neither", capabilities: gb200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: planning the GPU runtime the way the tenant checks do")
			plan := planTenantGPURuntime(tc.gpuRuntime, tc.capabilities, nil)
			err := requireNoMonitoringWithGPURuntime(plan, tc.monitoring)
			if !tc.refused {
				t.Log("Testing: the run goes ahead")
				require.NoError(t, err)
				return
			}
			t.Log("Testing: the run is refused, naming both flags")
			require.ErrorContains(t, err, "-e2e.monitoring-workers is 1")
			require.ErrorContains(t, err, "-e2e.tenant-gpu-runtime")
		})
	}
}

func TestAllowTenantNodeLabels(t *testing.T) {
	saved, savedRecipes := monitoringWorkers, kapsBenchRecipes
	t.Cleanup(func() { monitoringWorkers, kapsBenchRecipes = saved, savedRecipes })

	t.Log("Doing: building the stack of a run with no monitoring node")
	monitoringWorkers, kapsBenchRecipes = 0, nil
	stack := allowTenantNodeLabels(site.Stack{Arch: "x86_64"})

	t.Log("Testing: the stack keeps the chart's allowlist and its other fields")
	require.Nil(t, stack.NodeMetadataAllowlistedLabelKeys)
	require.Equal(t, "x86_64", stack.Arch)

	t.Log("Doing: building the stack of a run with one monitoring node, as -e2e.monitoring-workers=1 sets")
	monitoringWorkers, kapsBenchRecipes = 1, nil
	stack = allowTenantNodeLabels(site.Stack{Arch: "x86_64"})

	t.Log("Testing: the stack allowlists exactly the two node-role keys")
	require.Equal(t, []string{"node-role.kubernetes.io/worker", "node-role.kubernetes.io/monitoring"}, stack.NodeMetadataAllowlistedLabelKeys)
	require.Equal(t, "x86_64", stack.Arch)

	t.Log("Doing: building the stack of a run with no monitoring node that runs kaps-bench, as -e2e.kaps-bench-recipes sets")
	monitoringWorkers, kapsBenchRecipes = 0, []string{"nvke-scale/cluster-density-v2"}
	stack = allowTenantNodeLabels(site.Stack{Arch: "x86_64"})

	t.Log("Testing: the stack allowlists the worker key alone")
	require.Equal(t, []string{"node-role.kubernetes.io/worker"}, stack.NodeMetadataAllowlistedLabelKeys)
	require.Equal(t, "x86_64", stack.Arch)
}

func TestSetNodeProvisioningTimeout(t *testing.T) {
	require.Equal(t, "0s", flag.Lookup("e2e.node-provisioning-timeout").DefValue)

	t.Log("Doing: building the stack of a run that sets no node provisioning timeout")
	stack, err := setNodeProvisioningTimeout(site.Stack{Arch: "x86_64"}, 0)

	t.Log("Testing: the controller keeps its own default")
	require.NoError(t, err)
	require.Nil(t, stack.ControllerEnv)

	t.Log("Doing: building the stack of a run that sets 50 minutes, as the perf stream does")
	stack, err = setNodeProvisioningTimeout(site.Stack{Arch: "x86_64", ControllerEnv: map[string]string{"DGXC_REGION": "us-west"}}, 50*time.Minute)

	t.Log("Testing: the controller reads NODE_PROVISIONING_TIMEOUT beside the env it already had")
	require.NoError(t, err)
	require.Equal(t, map[string]string{"DGXC_REGION": "us-west", "NODE_PROVISIONING_TIMEOUT": "50m0s"}, stack.ControllerEnv)
	require.Equal(t, "x86_64", stack.Arch)

	t.Log("Doing: building the stack of a run that sets a negative timeout")
	_, err = setNodeProvisioningTimeout(site.Stack{}, -time.Minute)

	t.Log("Testing: the run is refused, naming the flag")
	require.ErrorContains(t, err, "-e2e.node-provisioning-timeout")
}

func TestTenantTerminatingTimeout(t *testing.T) {
	t.Log("Testing: a run that sets no timeout waits 45 minutes")
	require.Equal(t, "45m0s", flag.Lookup("e2e.tenant-terminating-timeout").DefValue)
	require.NoError(t, validateTenantTerminatingTimeout(2*time.Hour))

	t.Log("Testing: a zero or negative timeout is refused, naming the flag")
	require.ErrorContains(t, validateTenantTerminatingTimeout(0), "-e2e.tenant-terminating-timeout")
	require.ErrorContains(t, validateTenantTerminatingTimeout(-time.Minute), "-e2e.tenant-terminating-timeout")
}

func TestDeleteNodeTimeout(t *testing.T) {
	for _, tc := range []struct {
		name           string
		tenant, worker time.Duration
		want           time.Duration
	}{
		{name: "a stream without the worker timeout keeps its tenant wait plus 35 minutes", tenant: 120 * time.Minute, want: 155 * time.Minute},
		{name: "the perf stream adds both of its worker-bounded waits", tenant: 120 * time.Minute, worker: 15 * time.Minute, want: 185 * time.Minute},
		{name: "a short tenant wait keeps the 80 minute floor", tenant: 30 * time.Minute, want: 80 * time.Minute},
		{name: "a negative worker timeout is off and does not shorten the deadline", tenant: 120 * time.Minute, worker: -30 * time.Minute, want: 155 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Testing: the delete spec outlasts every wait the delete can take")
			require.Equal(t, tc.want, deleteNodeTimeout(tc.tenant, tc.worker))
		})
	}
}

func TestWorkerTerminatingTimeout(t *testing.T) {
	t.Log("Testing: a run that sets no timeout waits for every instance, so only a stream that sets it changes the delete")
	require.Equal(t, "0s", flag.Lookup("e2e.worker-terminating-timeout").DefValue)
}

func TestControlPlaneReleaser(t *testing.T) {
	workers := []string{"w-1"}
	for _, tc := range []struct {
		name      string
		instances terminationWaiter
		timeout   time.Duration
		workers   []string
		want      bool
	}{
		{name: "a releasing provider with the timeout set and workers to wait for", instances: &fakeInstances{}, timeout: 15 * time.Minute, workers: workers, want: true},
		{name: "the timeout unset", instances: &fakeInstances{}, timeout: 0, workers: workers},
		{name: "no workers to wait for", instances: &fakeInstances{}, timeout: 15 * time.Minute},
		{name: "a provider that cannot release", instances: waiterOnly{}, timeout: 15 * time.Minute, workers: workers},
		{name: "no provider", timeout: 15 * time.Minute, workers: workers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Testing: the suite releases the control planes itself only when all three hold")
			_, got := controlPlaneReleaser(tc.instances, tc.timeout, tc.workers)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestSplitInstances(t *testing.T) {
	t.Log("Doing: a tenant with one control-plane node, one worker and one monitoring node")
	nodes := []api.Node{
		{Name: "cp-1", ControlPlane: true, Nico: &api.NicoNodeProvider{InstanceID: "3f9c1e2a-7b4d-4c61-9e08-5a2d6b7c8f10"}},
		{Name: "w-1", Nico: &api.NicoNodeProvider{InstanceID: "8b2e4d61-0c3a-4f75-b9e2-1d6a7c3f5e04"}},
		{Name: "m-1", Nico: &api.NicoNodeProvider{InstanceID: "c41d7e90-2a6b-4f38-8d15-6e0b9a3c7f22"}},
	}

	t.Log("Testing: the control plane is split from the worker and monitoring nodes")
	controlPlanes, workers, err := splitInstances(nodes)
	require.NoError(t, err)
	require.Equal(t, []string{"3f9c1e2a-7b4d-4c61-9e08-5a2d6b7c8f10"}, controlPlanes)
	require.Equal(t, []string{"8b2e4d61-0c3a-4f75-b9e2-1d6a7c3f5e04", "c41d7e90-2a6b-4f38-8d15-6e0b9a3c7f22"}, workers)

	t.Log("Testing: a node naming no instance returns neither list and names the node")
	controlPlanes, workers, err = splitInstances(append(nodes, api.Node{Name: "w-2"}))
	require.ErrorContains(t, err, "w-2")
	require.Nil(t, controlPlanes)
	require.Nil(t, workers)
}

func TestReleaseControlPlanes(t *testing.T) {
	cp := []string{"3f9c1e2a-7b4d-4c61-9e08-5a2d6b7c8f10", "8b2e4d61-0c3a-4f75-b9e2-1d6a7c3f5e04"}
	workers := []string{"c41d7e90-2a6b-4f38-8d15-6e0b9a3c7f22"}
	notTerminating := errors.New("forge: instances not terminating: 8b2e4d61-0c3a-4f75-b9e2-1d6a7c3f5e04 (last Ready): context deadline exceeded")
	refused := errors.New("deleting instance 8b2e4d61-0c3a-4f75-b9e2-1d6a7c3f5e04: 409 Conflict")
	for _, tc := range []struct {
		name         string
		instances    *fakeInstances
		wantWaits    int
		wantFallback bool
		wantSummary  string
		wantErr      string
	}{
		{
			name:        "the runner releases both control planes",
			instances:   &fakeInstances{released: cp},
			wantWaits:   2,
			wantSummary: "tenant delete: workers Terminating after 0s; control planes released by the runner: " + cp[0] + ", " + cp[1],
		},
		{
			name:        "the controller had already released them",
			instances:   &fakeInstances{},
			wantWaits:   2,
			wantSummary: "tenant delete: workers Terminating after 0s; control planes released by the controller",
		},
		{
			name:         "a refused delete falls back to waiting for the controller",
			instances:    &fakeInstances{released: cp[:1], releaseErr: refused},
			wantWaits:    2,
			wantFallback: true,
			wantSummary: "tenant delete: workers Terminating after 0s; control planes released by the runner: " + cp[0] +
				"; waited for the controller to release the rest after: " + refused.Error(),
		},
		{
			name:         "control planes not yet Terminating fall back to waiting for the controller",
			instances:    &fakeInstances{released: cp, waitErrs: []error{nil, notTerminating}},
			wantWaits:    3,
			wantFallback: true,
			wantSummary: "tenant delete: workers Terminating after 0s; control planes released by the runner: " + cp[0] + ", " + cp[1] +
				"; waited for the controller to release the rest after: " + notTerminating.Error(),
		},
		{
			name:         "a fallback that runs out fails, naming the control planes",
			instances:    &fakeInstances{releaseErr: refused, waitErrs: []error{nil, notTerminating}},
			wantWaits:    2,
			wantFallback: true,
			wantSummary:  "tenant delete: workers Terminating after 0s; waited for the controller to release the control planes after: " + refused.Error(),
			wantErr:      cp[1],
		},
		{
			name:      "workers that never go Terminating fail before any release",
			instances: &fakeInstances{waitErrs: []error{notTerminating}},
			wantWaits: 1,
			wantErr:   "waiting for the workers",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Log("Doing: a delete that waits 15 minutes for the workers and 120 for a fallback")
			summary, err := releaseControlPlanes(t.Context(), tc.instances, tc.instances, cp, workers, 15*time.Minute, 120*time.Minute)

			t.Log("Testing: the waits taken, the summary and the error")
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.wantSummary, summary)
			require.Len(t, tc.instances.waits, tc.wantWaits)
			require.Equal(t, workers, tc.instances.waits[0])
			require.LessOrEqual(t, tc.instances.deadlines[0], 15*time.Minute)
			last := len(tc.instances.waits) - 1
			if tc.wantFallback {
				require.Equal(t, cp, tc.instances.waits[last])
				require.Greater(t, tc.instances.deadlines[last], 100*time.Minute, "the fallback waits under the tenant terminating timeout")
			} else {
				require.LessOrEqual(t, tc.instances.deadlines[last], 15*time.Minute)
			}
			if tc.wantWaits == 1 {
				require.Zero(t, tc.instances.releases, "no release once the workers fail")
			}
		})
	}
}

func TestForgeMonitoringPool(t *testing.T) {
	cpu := forge.InstanceType{Name: "cpu.himem.t1", ID: "cpu-type-uuid", Provides: map[string]string{"machineType": "cpu", "arch": "amd64"}}
	pools, err := tenantWorkerPools(3, 1, nil)
	require.NoError(t, err)

	t.Log("Doing: placing the pools of a site that names no support type")
	got, err := forgeMonitoringPool(pools, forge.Selection{CPU: cpu})

	t.Log("Testing: the pools are unchanged, so the monitoring pool takes the worker type as before")
	require.NoError(t, err)
	require.Equal(t, pools, got)

	t.Log("Doing: placing the pools of a site that names a support type")
	support := forge.InstanceType{Name: "support", ID: "support-type-uuid", Provides: cpu.Provides}
	got, err = forgeMonitoringPool(pools, forge.Selection{CPU: cpu, Support: support})

	t.Log("Testing: the monitoring pool takes the support type and the worker pool keeps the default")
	require.NoError(t, err)
	require.Empty(t, got[0].InstanceTypeID)
	require.Equal(t, "support-type-uuid", got[1].InstanceTypeID)
	require.Empty(t, pools[1].InstanceTypeID, "the caller's pools are not written")

	t.Log("Doing: placing the pools of an arm64 GPU tenant on a site whose support type is amd64")
	gb200 := forge.InstanceType{Name: "gpu.gb200", ID: "gpu-type-uuid", Provides: map[string]string{"machineType": "gpu", "arch": "arm64", "gpu": "gb200"}}
	_, err = forgeMonitoringPool(pools, forge.Selection{CPU: cpu, GPU: gb200, Support: support})

	t.Log("Testing: the run is refused, because the monitoring nodes would boot the workers' arm64 image")
	require.ErrorContains(t, err, "arm64")
}
