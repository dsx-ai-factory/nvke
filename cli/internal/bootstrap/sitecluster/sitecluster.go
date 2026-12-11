// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package sitecluster turns a bootstrap site spec into the controller request that creates
// the cluster from it.
//
// It is the whole of the translation between the two vocabularies. The
// site spec describes hosts an operator already owns; the controller API describes a
// Cluster API cluster. Keeping the mapping in one function, away from the
// command that runs it, means it can be read and tested as what it is: a
// statement of how a site cluster is expressed to the controller.
package sitecluster

import (
	"fmt"

	"k8s.io/utils/ptr"

	"github.com/dsx-ai-factory/nvke/cli/internal/bootstrap/sitespec"
	api "github.com/dsx-ai-factory/nvke/controller/api"
)

const (
	// provisionedAPIVersion is the API version of the infrastructure provider
	// for hosts that already exist (cluster-api-provider-provisioned).
	provisionedAPIVersion = "infrastructure.cluster.x-k8s.io/v1alpha1"

	provisionedClusterKind         = "ProvisionedCluster"
	provisionedMachineTemplateKind = "ProvisionedMachineTemplate"
)

// ClusterRequest builds the controller CreateCluster request that turns inv's
// pre-provisioned hosts into a Kubernetes cluster.
//
// The shape of the request is what makes it a site cluster:
//
//   - the request carries an infra payload and no nico payload. That is how the controller
//     selects CAPI mode over Forge mode.
//   - infra.cluster is a ProvisionedCluster whose site spec is the hosts
//     from the file. The provider hands one host to each machine; it creates
//     nothing.
//   - the control plane is a cluster-level controlPlaneConfig, one node per
//     host.
//   - controlPlaneConfig.infra.machineTemplate is a ProvisionedMachineTemplate
//     with an empty spec. Everything a machine needs is already in the
//     ProvisionedCluster's site spec, so there is nothing to say per machine.
func ClusterRequest(inv *sitespec.SiteSpec) (api.CreateClusterJSONRequestBody, error) {
	if inv == nil {
		return api.CreateClusterJSONRequestBody{}, fmt.Errorf("sitecluster: site spec is nil")
	}

	if inv.IsNico() {
		return nicoClusterRequest(inv)
	}

	hosts, err := provisionedHosts(inv)
	if err != nil {
		return api.CreateClusterJSONRequestBody{}, err
	}

	req := api.CreateClusterJSONRequestBody{
		Name:                          inv.ClusterName,
		ControlPlaneKubernetesVersion: inv.Cluster.K8sVersion,
		CniPlugin:                     api.CreateClusterRequestCniPlugin(inv.Cluster.CniName),
		EtcdEncrypted:                 inv.Cluster.EtcdEncryptionEnabled(),
		ControlPlaneConfig: &api.CreateClusterControlPlaneConfig{
			DesiredCount:         len(hosts),
			SystemReservedMemory: inv.Cluster.KubeletConfig.SystemReservedMemory,
			Infra: &api.InfraControlPlaneProvider{
				MachineTemplate: provisionedMachineTemplate(),
			},
			HostCustomization: hostCustomization(inv.Cluster.HostCustomization),
		},
		Infra: &api.InfraClusterProvider{
			Cluster: provisionedCluster(inv.ClusterName, hosts),
		},
	}

	applySharedSettings(&req, inv)
	return req, nil
}

// nicoClusterRequest builds the CreateCluster request for a site cluster whose
// machines CAPNICo allocates from a NICo site.
//
// It differs from the provisioned request only in where the machines come
// from: the request carries a nico payload and no infra payload, which is how
// CWE selects Forge mode, and the control-plane count is the spec's
// controlPlane.count instead of the length of a list.
func nicoClusterRequest(inv *sitespec.SiteSpec) (api.CreateClusterJSONRequestBody, error) {
	n := inv.Infra.Nico
	if n == nil {
		return api.CreateClusterJSONRequestBody{}, fmt.Errorf("sitecluster: site spec selects infra.provider %q but has no %s block",
			sitespec.ProviderNico, "infra.nico")
	}

	provider := n.ClusterProvider()
	if provider == nil {
		return api.CreateClusterJSONRequestBody{}, fmt.Errorf("sitecluster: infra.nico needs a remote")
	}

	// The control-plane block is the request's own struct, so it goes in as read;
	// the nico block is assembled from the fields that hold the organization,
	// site and VPC.
	req := api.CreateClusterJSONRequestBody{
		Name:                          inv.ClusterName,
		ControlPlaneKubernetesVersion: inv.Cluster.K8sVersion,
		CniPlugin:                     api.CreateClusterRequestCniPlugin(inv.Cluster.CniName),
		EtcdEncrypted:                 inv.Cluster.EtcdEncryptionEnabled(),
		Nico:                          provider,
		ControlPlaneConfig: &api.CreateClusterControlPlaneConfig{
			DesiredCount:         n.ControlPlane.Count,
			SystemReservedMemory: inv.Cluster.KubeletConfig.SystemReservedMemory,
			Nico:                 &n.ControlPlane.NicoControlPlaneProviderCreate,
			HostCustomization:    hostCustomization(inv.Cluster.HostCustomization),
		},
	}
	applySharedSettings(&req, inv)
	return req, nil
}

// hostCustomization returns the site spec's hostCustomization as the request's block
func hostCustomization(hc *sitespec.HostCustomization) *api.HostCustomization {
	if hc == nil || hc.PreBootstrap == nil || (len(hc.PreBootstrap.Files) == 0 && len(hc.PreBootstrap.Commands) == 0) {
		return nil
	}
	step := &api.HostCustomizationStep{Commands: append([]string(nil), hc.PreBootstrap.Commands...)}
	for _, file := range hc.PreBootstrap.Files {
		step.Files = append(step.Files, api.HostCustomizationFile{
			Path:        file.Path,
			Content:     ptr.Deref(file.Content, ""),
			Owner:       file.Owner,
			Permissions: file.Permissions,
		})
	}
	return &api.HostCustomization{PreBootstrap: step}
}

// applySharedSettings sets the request fields that mean the same thing whichever
// infrastructure supplies the machines.
func applySharedSettings(req *api.CreateClusterJSONRequestBody, inv *sitespec.SiteSpec) {
	if inv.Cluster.CniVersion != "" {
		req.CniVersion = &inv.Cluster.CniVersion
	}
	if network := clusterNetwork(inv); network != nil {
		req.Network = network
	}
	applyAPIEndpoint(req, inv)
}

// applyAPIEndpoint sets how the Kubernetes API endpoint is provided on a create
// request. It sends the site spec's loadBalancer when it has one, otherwise the
// deprecated controlPlaneVIP.
func applyAPIEndpoint(req *api.CreateClusterJSONRequestBody, inv *sitespec.SiteSpec) {
	lb := inv.Cluster.LoadBalancer
	if lb == nil {
		req.ControlPlaneVIP = inv.Cluster.ControlPlaneVIP
		return
	}

	out := &api.LoadBalancer{}
	if lb.External != nil {
		out.External = &api.ExternalLoadBalancer{Host: lb.External.Host}
	}
	if lb.KubeVIP != nil {
		out.KubeVIP = &api.KubeVIPLoadBalancer{Vip: lb.KubeVIP.VIP}
	}
	if lb.FirstMachineIP != nil {
		out.FirstMachineIP = &api.FirstMachineIPLoadBalancer{}
	}
	req.ControlPlaneConfig.LoadBalancer = out
}

// provisionedHosts renders the site spec's nodes as ProvisionedCluster hosts.
//
// A duplicate hostname or IP is rejected here rather than left to the provider.
// The provider keys an allocation on the host's IP address, so two entries
// sharing one would be two machines pointed at one running node — which it
// cannot detect and this can.
func provisionedHosts(inv *sitespec.SiteSpec) ([]map[string]interface{}, error) {
	nodes := inv.Cluster.Nodes
	if len(nodes) == 0 {
		return nil, fmt.Errorf("sitecluster: site spec must contain at least one node")
	}
	hosts := make([]map[string]interface{}, 0, len(nodes))
	seenName := make(map[string]bool, len(nodes))
	seenIP := make(map[string]bool, len(nodes))

	for _, node := range nodes {
		if seenName[node.Name] {
			return nil, fmt.Errorf("sitecluster: node name %q appears more than once in the site spec", node.Name)
		}
		if seenIP[node.IP] {
			return nil, fmt.Errorf("sitecluster: node IP %q appears more than once in the site spec", node.IP)
		}
		seenName[node.Name], seenIP[node.IP] = true, true
		host := map[string]interface{}{
			"hostname":  node.Name,
			"ipAddress": node.IP,
		}
		if node.TPMEKThumbprint != "" {
			host["tpmEkPubHash"] = node.TPMEKThumbprint
		}
		hosts = append(hosts, host)
	}
	return hosts, nil
}

// provisionedCluster builds the infrastructure resource from the site hosts.
// The controller receives the VIP separately in the create request.
func provisionedCluster(name string, hosts []map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": provisionedAPIVersion,
		"kind":       provisionedClusterKind,
		"metadata": map[string]interface{}{
			"name": name,
		},
		"spec": map[string]interface{}{
			"hosts": hosts,
		},
	}
}

// provisionedMachineTemplate is deliberately empty below the required
// structure. A machine of this provider is a claim on a host, so there is
// nothing to configure per machine.
func provisionedMachineTemplate() map[string]interface{} {
	return map[string]interface{}{
		"apiVersion": provisionedAPIVersion,
		"kind":       provisionedMachineTemplateKind,
		"spec": map[string]interface{}{
			"template": map[string]interface{}{
				"spec": map[string]interface{}{},
			},
		},
	}
}

// clusterNetwork passes the site spec's CIDRs through, or nil when it named
// neither and the controller's own defaults apply.
//
// Site-spec validation permits only OVN-Kubernetes. The controller still owns
// the CIDR rules; restating them here would be a second copy to keep in step.
func clusterNetwork(inv *sitespec.SiteSpec) *api.ClusterNetworkCreateConfig {
	if inv.Cluster.PodCidr == "" && inv.Cluster.ServiceCidr == "" {
		return nil
	}
	return &api.ClusterNetworkCreateConfig{
		PodCIDR:     inv.Cluster.PodCidr,
		ServiceCIDR: inv.Cluster.ServiceCidr,
	}
}
