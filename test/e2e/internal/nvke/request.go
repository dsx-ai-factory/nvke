// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvke

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/dsx-ai-factory/nvke/controller/api"
)

// Backend identifies the cluster infrastructure backend.
type Backend string

const (
	// BackendCAPD is the Cluster API Docker provider backend.
	BackendCAPD Backend = "capd"
	// BackendNicoContainers is the local CAPNico backend backed by Docker containers.
	BackendNicoContainers Backend = "nico-containers"
	// BackendNicoVMS is the local nico-vms Forge emulator backend.
	BackendNicoVMS Backend = "nico-vms"
	// BackendNicoForge is CAPNico against real Forge infrastructure. It builds
	// the same CAPI manifests as nico-containers, since CAPNico reconciles
	// both, and differs in the identifiers it names and in the two payloads
	// that turn a provisioned machine into an NVKE node.
	BackendNicoForge Backend = "nico-forge"

	capiSpecKey          = "spec"
	capiNameKey          = "name"
	nodeRoleWorker       = "worker"
	nodeRoleControlPlane = "control-plane"
)

// NodePoolSpec describes a single node pool to create.
type NodePoolSpec struct {
	Name, NodeNamePrefix string
	ControlPlane         bool
	DesiredNodeCount     int
	SystemReservedMemory string // optional, e.g. "1Gi"
	KubeReservedMemory   string // optional, e.g. "250Mi"

	// Infrastructure-specific pool fields. Nico containers use InstanceTypeID,
	// SubnetIDs, and SSHKeyGroupIDs; Nico Forge uses the same, with
	// VpcPrefixIDs in place of SubnetIDs at a site that attaches by prefix;
	// NICo VMs use InstanceTypeID, VpcPrefixIDs, SSHKeyGroupIDs, and the
	// profile/disk fields.
	InstanceTypeID        string
	SubnetIDs             []string
	VpcPrefixIDs          []string
	AutoNetwork           bool // a FLAT VPC: NICo attaches the machine, and no subnet or prefix is named
	SSHKeyGroupIDs        []string
	Release               string
	ConfigProfile         string
	DiskSelectionStrategy string // "smallest" | "largest"
	// NodeLabels are applied to the pool's nodes at creation by every builder but NICo VMs.
	NodeLabels map[string]string
	// NodeTaints are applied to the pool's nodes at creation by every builder but NICo VMs.
	NodeTaints []api.NodeTaint
	// IpxeScript, BootstrapFiles, PreBootstrapCommands and PostBootstrapCommands are a NICo VMs pool's explicit
	// bootstrap inputs, used in place of Release.
	IpxeScript            string
	BootstrapFiles        []api.CloudInitFile
	PreBootstrapCommands  []string
	PostBootstrapCommands []string
}

// ControlPlane describes the control-plane pools plus cluster-wide knobs.
type ControlPlane struct {
	Pools           []NodePoolSpec
	EtcdEncrypted   bool
	ControlPlaneVIP string

	// Config, when non-nil, provisions the control plane through the cluster-level
	// control-plane controller (CreateClusterControlPlaneConfig) with no
	// control-plane node pool. It is mutually exclusive with Pools.
	Config *ControlPlaneConfigSpec
}

// ControlPlaneConfigSpec describes a cluster-level control-plane configuration
// used by control-plane-controller provisioning (no control-plane node pool).
// CAPD supplies the CAPI machine template from an embedded skeleton. NICo VMs
// fill the Forge fields below instead.
type ControlPlaneConfigSpec struct {
	NodeAgentVersion string
	DesiredCount     int
	MaxSurge         *int

	InstanceTypeID       string
	Release              string
	ConfigProfile        string
	VpcPrefixIDs         []string
	SubnetIDs            []string
	AutoNetwork          bool
	SSHKeyGroupIDs       []string
	SystemReservedMemory string
	NodeLabels           map[string]string
	// IpxeScript, BootstrapFiles, PreBootstrapCommands and PostBootstrapCommands are a NICo VMs control plane's
	// explicit bootstrap inputs, used in place of Release.
	IpxeScript            string
	BootstrapFiles        []api.CloudInitFile
	PreBootstrapCommands  []string
	PostBootstrapCommands []string
}

// ClusterNetworkSpec describes the non-default network configuration to pass
// to cluster creation. ExpectedPodCIDRs is test-only metadata used by e2e
// validations and is not sent to the controller API.
type ClusterNetworkSpec struct {
	PodCIDR          string
	ServiceCIDR      string
	ExpectedPodCIDRs []string
}

// ClusterSpec is the backend-parameterized, N-pool description of a tenant
// cluster to create through the controller API.
type ClusterSpec struct {
	Name               string // base name; CreateCluster appends a timestamp for uniqueness
	Backend            Backend
	KubernetesVersion  string              // e.g. "1.34.2"
	CNIPlugin          string              // empty defaults to ovn-kubernetes; "calico" is an explicit override
	CNIVersion         string              // empty lets the controller default decide; a lane that installs a different stream names it
	CAPDNodeImage      string              // CAPD only: capd customImage, e.g. "cwe-capd-kindest-node:local"
	CAPDFailureDomains []CAPDFailureDomain // CAPD only: domains advertised by DockerCluster
	ControlPlane       ControlPlane
	Workers            []NodePoolSpec
	Network            *ClusterNetworkSpec
	// EnableCPNodeRecycling sets enableCPNodeRecycling true on the create request.
	// False leaves the field out, so the controller default applies.
	EnableCPNodeRecycling bool
	// SharedMaterialMode sets sharedMaterialMode on the create request. Empty
	// leaves the field out, so the controller default, sealed, applies.
	SharedMaterialMode api.CreateClusterRequestSharedMaterialMode

	// Infrastructure-specific cluster fields. Nico containers use SiteID and
	// VpcID inside their CAPI manifests; NICo VMs use all three as API fields.
	OrgID  string
	SiteID string
	VpcID  string

	// NodePayloads is required by nico-forge and ignored by everything else.
	NodePayloads *RolePayloads

	// NicoFailureDomainLabelKey is the NicoCluster's failureDomainLabelKey. Empty
	// leaves it unset, so CAPNICo publishes no failure domains.
	NicoFailureDomainLabelKey string

	// CertificateAuthorities is the create request's certificateAuthorities. Nil
	// leaves the field out, so the cluster's CAs are self-signed.
	CertificateAuthorities *api.CertificateAuthorities
}

// NodePayloads are the two things that turn a bare machine into an NVKE node:
// the iPXE script that boots the OS image, and the commands that install the
// NVKE packages before kubeadm runs.
//
// The simulator backends stub both, because a container boots no image and a
// seeded emulator needs no packages. Real hardware needs both to be right, and
// both name component versions, which is why a nico-forge run has to be told
// what it is qualifying.
type NodePayloads struct {
	IPXEScript         string
	PreKubeadmCommands []string
}

// RolePayloads is one set per role, because a cluster's control plane and its
// workers need not be the same architecture: a GB200 tenant puts arm64 workers
// behind an amd64 control plane, and each boots the OS image and installs the
// packages built for its own machine.
//
// Both are required rather than one defaulting to the other. A single-
// architecture cluster passes the same value twice, which is a line of code,
// whereas a silent fallback would let a mixed cluster boot half its nodes on
// the wrong image and say nothing.
type RolePayloads struct {
	ControlPlane NodePayloads
	Worker       NodePayloads
}

// CAPDFailureDomain is a DockerCluster placement domain and whether it can host control-plane nodes.
type CAPDFailureDomain struct {
	Name         string
	ControlPlane bool
}

var (
	//go:embed capd_cluster.json
	capdClusterJSON []byte
	//go:embed capd_nodepool.json
	capdNodePoolJSON []byte
	//go:embed capd_control_plane_config.json
	capdControlPlaneConfigJSON []byte
)

// ContainerCAPIReadyCommands prepares a container-backed CAPI node for kubeadm.
func ContainerCAPIReadyCommands() []string {
	var commands []string
	// Cloud-init replaces the agent arguments baked into the container node image.
	// Restore the E2E bundle source before kubeadm init needs it for CNI installation.
	//
	// nvke-, where the bare-metal template says nke-, and the difference is not
	// an oversight: this image is BUILT FROM THIS CHECKOUT at bake time, so it
	// carries whatever #1565 renamed the unit to, while a bare-metal run boots a
	// published os-image release that predates that rename. Pinning nke- here
	// restarts a unit the container does not have, sh -ec takes the block with
	// it, cloud-init never reaches multi-user.target, and the control-plane
	// machine never gets a nodeRef -- a ten-minute provisioning timeout whose
	// message says nothing about an agent. See #1600 for where the bare-metal
	// pin is removed; this half moves with the image it is built from.
	bundleServerURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NKE_E2E_BUNDLE_SERVER_URL")), "/")
	if bundleServerURL != "" {
		commands = append(commands, fmt.Sprintf(
			`sh -ec 'agent_env=/etc/default/nvke-agent; sed_url=$(printf "%%s" "$1" | sed "s/[\\\\&|]/\\\\&/g"); sed -E -i.bak "/^AGENT_ARGS=/ { s/ --(bundle-server-url|index-file-url)(=[^ \" ]+| [^ \" ]+)//g; s/^AGENT_ARGS=\"--disable-mlx5-rescan ?/AGENT_ARGS=\"/; s/ --disable-mlx5-rescan//g; s|\"$| --disable-mlx5-rescan --bundle-server-url ${sed_url}/ --index-file-url ${sed_url}/index.json\"|; }" "$agent_env"; rm -f "$agent_env.bak"; systemctl restart nvke-agent.service' -- %s`,
			shellQuote(bundleServerURL),
		))
	}
	return append(commands,
		"mkdir -p /run/cluster-api",
		"echo success > /run/cluster-api/bootstrap-success.complete",
	)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// BuildCreateRequest dispatches to the backend-specific request builder.
//
// Exported for internal/nvkectl, which writes the same request to a file and
// creates it through the CLI. Sharing the builder is what keeps the CLI-driven
// table entry differing from its REST counterpart in transport alone.
func BuildCreateRequest(spec ClusterSpec) (api.CreateClusterRequest, error) {
	req, err := buildBackendCreateRequest(spec)
	if err != nil {
		return req, err
	}
	if spec.EnableCPNodeRecycling {
		enable := true
		req.EnableCPNodeRecycling = &enable
	}
	if spec.CertificateAuthorities != nil {
		authorities := *spec.CertificateAuthorities
		req.CertificateAuthorities = &authorities
	}
	if spec.SharedMaterialMode != "" {
		mode := spec.SharedMaterialMode
		req.SharedMaterialMode = &mode
	}
	return req, nil
}

// buildBackendCreateRequest builds the backend-specific part of the create request.
func buildBackendCreateRequest(spec ClusterSpec) (api.CreateClusterRequest, error) {
	switch spec.Backend {
	case BackendCAPD:
		return buildCAPDRequest(spec)
	case BackendNicoContainers:
		return buildNicoRequest(spec)
	case BackendNicoVMS:
		return buildNicoVMSRequest(spec)
	case BackendNicoForge:
		return buildNicoForgeRequest(spec)
	default:
		return api.CreateClusterRequest{}, fmt.Errorf("unsupported backend %q", spec.Backend)
	}
}

// requestedCNIPlugin returns the CNI named by plugin, or ovn-kubernetes when plugin is empty.
func requestedCNIPlugin(plugin string) api.CreateClusterRequestCniPlugin {
	if plugin == "" {
		return api.CreateClusterRequestCniPluginOvnKubernetes
	}
	return api.CreateClusterRequestCniPlugin(plugin)
}

// requestedCNIVersion returns version for the request, or nil when it is empty
// so the controller supplies its own default.
//
// A lane that installs the CNI itself has to name what it installed. The agent
// resolves an empty version to its own baked default, which is the stream the
// node image carries, so leaving this unset on a lane that installed a
// different one fails the charts presence check rather than the install.
func requestedCNIVersion(version string) *string {
	if version == "" {
		return nil
	}
	return &version
}

// buildNicoRequest builds a CAPI request whose infrastructure manifests are
// consumed by CAPNico. The fixed mock identifiers are supplied by the caller
// through spec so this builder remains independent of a particular test seed.
func buildNicoRequest(spec ClusterSpec) (api.CreateClusterRequest, error) {
	return buildCAPNicoRequest(spec, containerNodePayloads)
}

// buildNicoForgeRequest builds the same CAPI request against real Forge. The
// manifests are identical to nico-containers, which is the point: CAPNico is
// what reconciles them either way, so running on hardware exercises the same
// request path rather than a parallel one.
//
// What differs is that the payloads have to be real. A container reaches
// kubeadm whatever the iPXE script says; a Forge instance boots the script it
// is given and comes up with only the packages it was told to install.
func buildNicoForgeRequest(spec ClusterSpec) (api.CreateClusterRequest, error) {
	if spec.NodePayloads == nil {
		return api.CreateClusterRequest{}, fmt.Errorf("nico-forge requires node payloads: a real machine boots an image and installs packages")
	}
	payloads := *spec.NodePayloads
	for _, role := range []struct {
		name     string
		payloads NodePayloads
	}{
		{"control plane", payloads.ControlPlane},
		{"worker", payloads.Worker},
	} {
		if role.payloads.IPXEScript == "" {
			return api.CreateClusterRequest{}, fmt.Errorf("nico-forge requires a %s iPXE script: without one the instance boots nothing", role.name)
		}
		if len(role.payloads.PreKubeadmCommands) == 0 {
			return api.CreateClusterRequest{}, fmt.Errorf("nico-forge requires %s pre-kubeadm commands: without them the node has no nke-agent", role.name)
		}
	}

	return buildCAPNicoRequest(spec, func(controlPlane bool) NodePayloads {
		if controlPlane {
			return payloads.ControlPlane
		}
		return payloads.Worker
	})
}

// containerNodePayloads stubs both payloads for the container backend. The
// iPXE script is never booted and the marker file is what stands in for an
// agent that a container does not run.
func containerNodePayloads(controlPlane bool) NodePayloads {
	return NodePayloads{
		IPXEScript:         fmt.Sprintf("#!ipxe\necho local-nico-%s\n", nodeRole(controlPlane)),
		PreKubeadmCommands: ContainerCAPIReadyCommands(),
	}
}

func nodeRole(controlPlane bool) string {
	if controlPlane {
		return nodeRoleControlPlane
	}
	return nodeRoleWorker
}

// buildCAPNicoRequest is the CAPNico request both Nico CAPI backends build.
// payloads is a function of the node's role because the container stub names
// the role in its iPXE line; a real backend ignores the argument.
func buildCAPNicoRequest(spec ClusterSpec, payloads func(controlPlane bool) NodePayloads) (api.CreateClusterRequest, error) {
	siteID, err := uuid.Parse(spec.SiteID)
	if err != nil {
		return api.CreateClusterRequest{}, fmt.Errorf("parsing Nico site ID %q: %w", spec.SiteID, err)
	}
	vpcID, err := uuid.Parse(spec.VpcID)
	if err != nil {
		return api.CreateClusterRequest{}, fmt.Errorf("parsing Nico VPC ID %q: %w", spec.VpcID, err)
	}
	name := timestampedName(spec.Name)
	nicoClusterSpec := map[string]any{"siteID": siteID.String()}
	if spec.NicoFailureDomainLabelKey != "" {
		nicoClusterSpec["failureDomainLabelKey"] = spec.NicoFailureDomainLabelKey
	}

	req := api.CreateClusterRequest{
		Name:                          name,
		ControlPlaneKubernetesVersion: spec.KubernetesVersion,
		CniPlugin:                     requestedCNIPlugin(spec.CNIPlugin),
		CniVersion:                    requestedCNIVersion(spec.CNIVersion),
		EtcdEncrypted:                 spec.ControlPlane.EtcdEncrypted,
		Infra: &api.InfraClusterProvider{
			Cluster: map[string]any{
				"apiVersion": "infrastructure.cluster.x-k8s.io/v1alpha1",
				"kind":       "NicoCluster",
				"metadata": map[string]any{
					capiNameKey: name,
				},
				capiSpecKey: nicoClusterSpec,
			},
		},
	}
	applyNetworkConfig(&req, spec.Network)

	for _, ps := range orderedPools(spec) {
		pool, err := buildNicoNodePool(req.Name, vpcID, ps, payloads(ps.ControlPlane))
		if err != nil {
			return api.CreateClusterRequest{}, fmt.Errorf("building Nico node pool %q: %w", ps.Name, err)
		}
		if req.NodePools == nil {
			req.NodePools = &[]api.NodePoolCreateConfig{}
		}
		*req.NodePools = append(*req.NodePools, pool)
	}

	if spec.ControlPlane.Config != nil {
		cfg, err := buildNicoControlPlaneConfig(req.Name, vpcID, spec, payloads(true))
		if err != nil {
			return api.CreateClusterRequest{}, fmt.Errorf("building control plane config: %w", err)
		}
		req.ControlPlaneConfig = cfg
	}

	return req, nil
}

// buildNicoControlPlaneConfig builds the cluster-level control-plane config for
// control-plane-controller provisioning, where the control plane has no owning
// node pool. A NICo control-plane node is shaped exactly like a NICo pool node,
// so this borrows buildNicoNodePool's machine template rather than repeating it.
func buildNicoControlPlaneConfig(clusterName string, vpcID uuid.UUID, spec ClusterSpec, payloads NodePayloads) (*api.CreateClusterControlPlaneConfig, error) {
	cp := spec.ControlPlane.Config
	pool, err := buildNicoNodePool(clusterName, vpcID, NodePoolSpec{
		Name:                 nodeRoleControlPlane,
		NodeNamePrefix:       "cp",
		ControlPlane:         true,
		DesiredNodeCount:     cp.DesiredCount,
		SystemReservedMemory: cp.SystemReservedMemory,
		InstanceTypeID:       cp.InstanceTypeID,
		SubnetIDs:            cp.SubnetIDs,
		VpcPrefixIDs:         cp.VpcPrefixIDs,
		AutoNetwork:          cp.AutoNetwork,
		SSHKeyGroupIDs:       cp.SSHKeyGroupIDs,
	}, payloads)
	if err != nil {
		return nil, err
	}
	//exhaustruct:ignore
	return &api.CreateClusterControlPlaneConfig{
		DesiredCount:         cp.DesiredCount,
		MaxSurge:             cp.MaxSurge,
		LoadBalancer:         kubeVIPLoadBalancer(spec.ControlPlane.ControlPlaneVIP),
		SystemReservedMemory: pool.SystemReservedMemory,
		NodeLabels:           cp.NodeLabels,
		Infra: &api.InfraControlPlaneProvider{
			PreKubeadmCommands: pool.Infra.PreKubeadmCommands,
			MachineTemplate:    pool.Infra.MachineTemplate,
		},
	}, nil
}

func buildNicoNodePool(clusterName string, vpcID uuid.UUID, spec NodePoolSpec, payloads NodePayloads) (api.NodePoolCreateConfig, error) {
	instanceTypeID, err := uuid.Parse(spec.InstanceTypeID)
	if err != nil {
		return api.NodePoolCreateConfig{}, fmt.Errorf("parsing instance type ID %q: %w", spec.InstanceTypeID, err)
	}
	sshKeyGroupIDs, err := parseUUIDs(spec.SSHKeyGroupIDs)
	if err != nil {
		return api.NodePoolCreateConfig{}, fmt.Errorf("parsing SSH key group IDs: %w", err)
	}

	sshKeyGroups := make([]string, 0, len(sshKeyGroupIDs))
	for _, sshKeyGroupID := range sshKeyGroupIDs {
		sshKeyGroups = append(sshKeyGroups, sshKeyGroupID.String())
	}
	machine := map[string]any{
		"vpcID":                   vpcID.String(),
		"instanceTypeID":          instanceTypeID.String(),
		"cloudInitInjectHostname": true,
		"ipxeScript":              payloads.IPXEScript,
		"sshKeyGroupIDs":          sshKeyGroups,
	}
	// CAPNICo takes exactly one of the two.
	if spec.AutoNetwork {
		if len(spec.SubnetIDs) > 0 || len(spec.VpcPrefixIDs) > 0 {
			return api.NodePoolCreateConfig{}, fmt.Errorf("an autoNetwork pool names no subnet or VPC prefix: NICo attaches the machine itself")
		}
		machine["autoNetwork"] = true
	} else {
		var interfaces []map[string]any
		if interfaces, err = nicoMachineInterfaces(spec.SubnetIDs, spec.VpcPrefixIDs); err != nil {
			return api.NodePoolCreateConfig{}, err
		}
		machine["interfaces"] = interfaces
	}
	pool := api.NodePoolCreateConfig{
		Name:                 spec.Name,
		NodeNamePrefix:       spec.NodeNamePrefix,
		ControlPlane:         spec.ControlPlane,
		DesiredNodeCount:     spec.DesiredNodeCount,
		SystemReservedMemory: spec.SystemReservedMemory,
		NodeLabels:           spec.NodeLabels,
		NodeTaints:           spec.NodeTaints,
		Infra: &api.InfraNodePoolProvider{
			PreKubeadmCommands: payloads.PreKubeadmCommands,
			MachineTemplate: map[string]any{
				"apiVersion": "infrastructure.cluster.x-k8s.io/v1alpha1",
				"kind":       "NicoMachineTemplate",
				"metadata": map[string]any{
					capiNameKey: fmt.Sprintf("%s-%s-template", clusterName, spec.Name),
				},
				capiSpecKey: map[string]any{
					"template": map[string]any{
						capiSpecKey: machine,
					},
				},
			},
		},
	}

	return pool, nil
}

// nicoMachineInterfaces is a NicoMachine's network attachments: one per
// subnet on a fabric that attaches by subnet, or one per VPC prefix on one
// that attaches by prefix. CAPNico takes exactly one of the two on each
// interface, and a site is one kind of fabric or the other, so a pool naming
// both is a mistake rather than two attachments.
func nicoMachineInterfaces(subnets, vpcPrefixes []string) ([]map[string]any, error) {
	subnetIDs, err := parseUUIDs(subnets)
	if err != nil {
		return nil, fmt.Errorf("parsing subnet IDs: %w", err)
	}
	vpcPrefixIDs, err := parseUUIDs(vpcPrefixes)
	if err != nil {
		return nil, fmt.Errorf("parsing VPC prefix IDs: %w", err)
	}

	key, ids := "subnetID", subnetIDs
	switch {
	case len(subnetIDs) > 0 && len(vpcPrefixIDs) > 0:
		return nil, fmt.Errorf("both subnet IDs and VPC prefix IDs are set; a site attaches by one or the other")
	case len(vpcPrefixIDs) > 0:
		key, ids = "vpcPrefixID", vpcPrefixIDs
	case len(subnetIDs) == 0:
		return nil, fmt.Errorf("at least one subnet ID or VPC prefix ID is required")
	}

	interfaces := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		interfaces = append(interfaces, map[string]any{key: id.String()})
	}
	return interfaces, nil
}

// buildCAPDRequest stamps the embedded CAPD skeletons with the values from spec
// and returns the generated-API request.
func buildCAPDRequest(spec ClusterSpec) (api.CreateClusterRequest, error) {
	var req api.CreateClusterRequest
	if err := json.Unmarshal(capdClusterJSON, &req); err != nil {
		return api.CreateClusterRequest{}, fmt.Errorf("unmarshaling cluster skeleton: %w", err)
	}

	req.Name = timestampedName(spec.Name)
	req.ControlPlaneKubernetesVersion = spec.KubernetesVersion
	req.CniPlugin = requestedCNIPlugin(spec.CNIPlugin)
	req.CniVersion = requestedCNIVersion(spec.CNIVersion)
	req.EtcdEncrypted = spec.ControlPlane.EtcdEncrypted
	applyNetworkConfig(&req, spec.Network)
	if req.Infra == nil {
		return api.CreateClusterRequest{}, fmt.Errorf("CAPD cluster skeleton is missing infra.cluster")
	}
	if err := setMapPath(req.Infra.Cluster, req.Name, "metadata", capiNameKey); err != nil {
		return api.CreateClusterRequest{}, fmt.Errorf("setting infra cluster name: %w", err)
	}
	if len(spec.CAPDFailureDomains) > 0 {
		domains := make([]map[string]any, 0, len(spec.CAPDFailureDomains))
		for _, domain := range spec.CAPDFailureDomains {
			domains = append(domains, map[string]any{capiNameKey: domain.Name, "controlPlane": domain.ControlPlane})
		}
		if err := setMapPath(req.Infra.Cluster, domains, capiSpecKey, "failureDomains"); err != nil {
			return api.CreateClusterRequest{}, fmt.Errorf("setting CAPD failure domains: %w", err)
		}
	}

	for _, ps := range orderedPools(spec) {
		pool, err := buildCAPDNodePool(ps, spec.CAPDNodeImage)
		if err != nil {
			return api.CreateClusterRequest{}, fmt.Errorf("building node pool %q: %w", ps.Name, err)
		}
		if req.NodePools == nil {
			req.NodePools = &[]api.NodePoolCreateConfig{}
		}
		*req.NodePools = append(*req.NodePools, pool)
	}

	if spec.ControlPlane.Config != nil {
		cfg, err := buildCAPDControlPlaneConfig(spec)
		if err != nil {
			return api.CreateClusterRequest{}, fmt.Errorf("building control plane config: %w", err)
		}
		req.ControlPlaneConfig = cfg
	}

	return req, nil
}

// buildCAPDControlPlaneConfig stamps the embedded control-plane-config skeleton
// (a DockerMachineTemplate carrying the CAPD node image) with the caller's
// desired count, surge and system-reserved memory. It is used for
// control-plane-controller provisioning, where the control plane has no owning
// node pool.
func buildCAPDControlPlaneConfig(spec ClusterSpec) (*api.CreateClusterControlPlaneConfig, error) {
	var cfg api.CreateClusterControlPlaneConfig
	if err := json.Unmarshal(capdControlPlaneConfigJSON, &cfg); err != nil {
		return nil, fmt.Errorf("unmarshaling control plane config skeleton: %w", err)
	}
	if spec.ControlPlane.Config.NodeAgentVersion != "" {
		cfg.NodeAgentConfig = &api.NodeAgentConfig{Version: &spec.ControlPlane.Config.NodeAgentVersion}
	}
	cfg.DesiredCount = spec.ControlPlane.Config.DesiredCount
	cfg.MaxSurge = spec.ControlPlane.Config.MaxSurge
	cfg.LoadBalancer = kubeVIPLoadBalancer(spec.ControlPlane.ControlPlaneVIP)
	if spec.ControlPlane.Config.SystemReservedMemory != "" {
		cfg.SystemReservedMemory = spec.ControlPlane.Config.SystemReservedMemory
	}
	cfg.NodeLabels = spec.ControlPlane.Config.NodeLabels
	if cfg.Infra == nil {
		return nil, fmt.Errorf("CAPD control plane config skeleton is missing infra.machineTemplate")
	}
	cfg.Infra.PreKubeadmCommands = ContainerCAPIReadyCommands()
	if err := setMapPath(cfg.Infra.MachineTemplate, spec.CAPDNodeImage, capiSpecKey, "template", capiSpecKey, "customImage"); err != nil {
		return nil, fmt.Errorf("setting control plane custom image: %w", err)
	}
	return &cfg, nil
}

func buildCAPDNodePool(spec NodePoolSpec, nodeImage string) (api.NodePoolCreateConfig, error) {
	var pool api.NodePoolCreateConfig
	if err := json.Unmarshal(capdNodePoolJSON, &pool); err != nil {
		return api.NodePoolCreateConfig{}, fmt.Errorf("unmarshaling node pool skeleton: %w", err)
	}

	pool.Name = spec.Name
	pool.NodeNamePrefix = spec.NodeNamePrefix
	pool.ControlPlane = spec.ControlPlane
	pool.DesiredNodeCount = spec.DesiredNodeCount
	if spec.SystemReservedMemory != "" {
		pool.SystemReservedMemory = spec.SystemReservedMemory
	}
	if spec.KubeReservedMemory != "" {
		pool.KubeReservedMemory = spec.KubeReservedMemory
	}
	if len(spec.NodeLabels) > 0 {
		pool.NodeLabels = spec.NodeLabels
	}
	if len(spec.NodeTaints) > 0 {
		pool.NodeTaints = spec.NodeTaints
	}
	if pool.Infra == nil {
		return api.NodePoolCreateConfig{}, fmt.Errorf("CAPD node pool skeleton is missing infra.machineTemplate")
	}
	pool.Infra.PreKubeadmCommands = ContainerCAPIReadyCommands()
	if err := setMapPath(pool.Infra.MachineTemplate, nodeImage, capiSpecKey, "template", capiSpecKey, "customImage"); err != nil {
		return api.NodePoolCreateConfig{}, fmt.Errorf("setting custom image: %w", err)
	}

	return pool, nil
}

// CAPDNodePoolRequest builds a standalone create-node-pool request for a CAPD
// cluster from spec.
func CAPDNodePoolRequest(clusterID uuid.UUID, spec NodePoolSpec, nodeImage string) (api.CreateNodePoolRequest, error) {
	pool, err := buildCAPDNodePool(spec, nodeImage)
	if err != nil {
		return api.CreateNodePoolRequest{}, err
	}
	return nodePoolRequest(clusterID, pool), nil
}

// buildNicoVMSRequest builds a Forge-backed create request (no CAPI manifests).
// The Forge identifiers come from spec; see test/e2e/oidc_test.go for the
// nico-vms seed values.
func buildNicoVMSRequest(spec ClusterSpec) (api.CreateClusterRequest, error) {
	siteID, err := uuid.Parse(spec.SiteID)
	if err != nil {
		return api.CreateClusterRequest{}, fmt.Errorf("parsing site ID %q: %w", spec.SiteID, err)
	}
	vpcID, err := uuid.Parse(spec.VpcID)
	if err != nil {
		return api.CreateClusterRequest{}, fmt.Errorf("parsing VPC ID %q: %w", spec.VpcID, err)
	}

	teleportDisabled := false
	req := api.CreateClusterRequest{
		Name:                          timestampedName(spec.Name),
		ControlPlaneKubernetesVersion: spec.KubernetesVersion,
		CniPlugin:                     requestedCNIPlugin(spec.CNIPlugin),
		CniVersion:                    requestedCNIVersion(spec.CNIVersion),
		EtcdEncrypted:                 spec.ControlPlane.EtcdEncrypted,
		TeleportEnabled:               &teleportDisabled,
		Nico: &api.NicoClusterProvider{
			OrgID:  spec.OrgID,
			SiteID: siteID,
			VpcID:  vpcID,
		},
	}
	applyNetworkConfig(&req, spec.Network)

	for _, ps := range orderedPools(spec) {
		pool, err := buildNicoVMSNodePool(ps)
		if err != nil {
			return api.CreateClusterRequest{}, fmt.Errorf("building node pool %q: %w", ps.Name, err)
		}
		if req.NodePools == nil {
			req.NodePools = &[]api.NodePoolCreateConfig{}
		}
		*req.NodePools = append(*req.NodePools, pool)
	}

	if spec.ControlPlane.Config != nil {
		cfg, err := buildNicoVMSControlPlaneConfig(spec)
		if err != nil {
			return api.CreateClusterRequest{}, fmt.Errorf("building control plane config: %w", err)
		}
		req.ControlPlaneConfig = cfg
	}

	return req, nil
}

func buildNicoVMSControlPlaneConfig(spec ClusterSpec) (*api.CreateClusterControlPlaneConfig, error) {
	cp := spec.ControlPlane.Config
	if cp.InstanceTypeID == "" {
		return nil, fmt.Errorf("control plane config requires instanceTypeID")
	}
	instanceTypeID, err := uuid.Parse(cp.InstanceTypeID)
	if err != nil {
		return nil, fmt.Errorf("parsing instance type ID %q: %w", cp.InstanceTypeID, err)
	}
	vpcPrefixIDs, err := parseUUIDs(cp.VpcPrefixIDs)
	if err != nil {
		return nil, fmt.Errorf("parsing VPC prefix IDs: %w", err)
	}
	sshKeyGroupIDs, err := parseUUIDs(cp.SSHKeyGroupIDs)
	if err != nil {
		return nil, fmt.Errorf("parsing SSH key group IDs: %w", err)
	}
	if len(vpcPrefixIDs) == 0 {
		return nil, fmt.Errorf("control plane config requires vpcPrefixIDs")
	}
	if (cp.Release == "" && cp.IpxeScript == "") || cp.ConfigProfile == "" {
		return nil, fmt.Errorf("control plane config requires release or ipxeScript, and configProfile")
	}

	teleportDisabled := false
	systemReserved := cp.SystemReservedMemory
	if systemReserved == "" {
		systemReserved = "1Gi"
	}
	return &api.CreateClusterControlPlaneConfig{
		DesiredCount: cp.DesiredCount,
		MaxSurge:     cp.MaxSurge,
		LoadBalancer: kubeVIPLoadBalancer(spec.ControlPlane.ControlPlaneVIP),
		Nico: &api.NicoControlPlaneProviderCreate{
			InstanceTypePreference: []uuid.UUID{instanceTypeID},
			VpcPrefixIDs:           vpcPrefixIDs,
			SSHKeyGroupIDs:         sshKeyGroupIDs,
			Release:                cp.Release,
			ConfigProfile:          cp.ConfigProfile,
			IpxeScript:             cp.IpxeScript,
			BootstrapFiles:         cp.BootstrapFiles,
			PreBootstrapCommands:   cp.PreBootstrapCommands,
			PostBootstrapCommands:  cp.PostBootstrapCommands,
		},
		SystemReservedMemory: systemReserved,
		TeleportEnabled:      &teleportDisabled,
		NodeLabels:           cp.NodeLabels,
	}, nil
}

func kubeVIPLoadBalancer(vip string) *api.LoadBalancer {
	if vip == "" {
		return nil
	}
	return &api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: vip}}
}

func applyNetworkConfig(req *api.CreateClusterRequest, spec *ClusterNetworkSpec) {
	if spec == nil || (strings.TrimSpace(spec.PodCIDR) == "" && strings.TrimSpace(spec.ServiceCIDR) == "") {
		return
	}
	req.Network = &api.ClusterNetworkCreateConfig{
		PodCIDR:     spec.PodCIDR,
		ServiceCIDR: spec.ServiceCIDR,
	}
}

func buildNicoVMSNodePool(spec NodePoolSpec) (api.NodePoolCreateConfig, error) {
	instanceTypeID, err := uuid.Parse(spec.InstanceTypeID)
	if err != nil {
		return api.NodePoolCreateConfig{}, fmt.Errorf("parsing instance type ID %q: %w", spec.InstanceTypeID, err)
	}
	vpcPrefixIDs, err := parseUUIDs(spec.VpcPrefixIDs)
	if err != nil {
		return api.NodePoolCreateConfig{}, fmt.Errorf("parsing VPC prefix IDs: %w", err)
	}
	sshKeyGroupIDs, err := parseUUIDs(spec.SSHKeyGroupIDs)
	if err != nil {
		return api.NodePoolCreateConfig{}, fmt.Errorf("parsing SSH key group IDs: %w", err)
	}

	pool := api.NodePoolCreateConfig{
		Name:             spec.Name,
		NodeNamePrefix:   spec.NodeNamePrefix,
		ControlPlane:     spec.ControlPlane,
		DesiredNodeCount: spec.DesiredNodeCount,
		Nico: &api.NicoNodePoolProvider{
			InstanceTypeID:        instanceTypeID,
			VpcPrefixIDs:          vpcPrefixIDs,
			SSHKeyGroupIDs:        &sshKeyGroupIDs,
			Release:               spec.Release,
			ConfigProfile:         spec.ConfigProfile,
			DiskSelectionStrategy: api.DiskSelectionStrategyCreate(spec.DiskSelectionStrategy),
			IpxeScript:            spec.IpxeScript,
			BootstrapFiles:        spec.BootstrapFiles,
			PreBootstrapCommands:  spec.PreBootstrapCommands,
			PostBootstrapCommands: spec.PostBootstrapCommands,
		},
	}
	if spec.SystemReservedMemory != "" {
		pool.SystemReservedMemory = spec.SystemReservedMemory
	}
	if spec.KubeReservedMemory != "" {
		pool.KubeReservedMemory = spec.KubeReservedMemory
	}

	return pool, nil
}

// NicoVMSNodePoolRequest builds a standalone create-node-pool request for a
// nico-vms cluster from spec. It delegates the UUID parsing and field shaping
// to buildNicoVMSNodePool so the two stay in sync, adding only the owning cluster
// ID that the CreateNodePool endpoint requires (unlike the cluster-create path,
// which nests the pool inside the cluster request).
func NicoVMSNodePoolRequest(clusterID uuid.UUID, spec NodePoolSpec) (api.CreateNodePoolRequest, error) {
	pool, err := buildNicoVMSNodePool(spec)
	if err != nil {
		return api.CreateNodePoolRequest{}, err
	}
	return nodePoolRequest(clusterID, pool), nil
}

// NicoNodePoolRequest is NicoVMSNodePoolRequest for the container-backed NICo
// topology. buildNicoNodePool names the machine template after the cluster and
// reads the VPC from the spec, so both are arguments here where the VMS builder
// needs neither.
func NicoNodePoolRequest(clusterID uuid.UUID, clusterName, vpcID string, spec NodePoolSpec) (api.CreateNodePoolRequest, error) {
	vpc, err := uuid.Parse(vpcID)
	if err != nil {
		return api.CreateNodePoolRequest{}, fmt.Errorf("parsing VPC ID %q: %w", vpcID, err)
	}
	pool, err := buildNicoNodePool(clusterName, vpc, spec, containerNodePayloads(spec.ControlPlane))
	if err != nil {
		return api.CreateNodePoolRequest{}, err
	}
	return nodePoolRequest(clusterID, pool), nil
}

func nodePoolRequest(clusterID uuid.UUID, pool api.NodePoolCreateConfig) api.CreateNodePoolRequest {
	//exhaustruct:enforce
	return api.CreateNodePoolRequest{
		ClusterID:                   clusterID,
		Name:                        pool.Name,
		SystemReservedMemory:        pool.SystemReservedMemory,
		KubeReservedMemory:          pool.KubeReservedMemory,
		ControlPlane:                pool.ControlPlane,
		MachineAnnotations:          pool.MachineAnnotations,
		MachineLabels:               pool.MachineLabels,
		NodeLabels:                  pool.NodeLabels,
		NodeTaints:                  pool.NodeTaints,
		DesiredNodeCount:            pool.DesiredNodeCount,
		Infra:                       pool.Infra,
		Description:                 pool.Description,
		Nico:                        pool.Nico,
		LaunchLayer:                 pool.LaunchLayer,
		NodeNamePrefix:              pool.NodeNamePrefix,
		AutoProvisionDisabled:       pool.AutoProvisionDisabled,
		AutoModeDisabled:            pool.AutoModeDisabled,
		ProvisioningMonitorDisabled: pool.ProvisioningMonitorDisabled,
		RecycleBudget:               pool.RecycleBudget,
		TeleportEnabled:             pool.TeleportEnabled,
		NodeAgentConfig:             pool.NodeAgentConfig,
	}
}

// orderedPools returns the control-plane pools (forced controlPlane=true) first,
// followed by the worker pools (forced controlPlane=false).
func orderedPools(spec ClusterSpec) []NodePoolSpec {
	pools := make([]NodePoolSpec, 0, len(spec.ControlPlane.Pools)+len(spec.Workers))
	for _, cpPool := range spec.ControlPlane.Pools {
		cpPool.ControlPlane = true
		pools = append(pools, cpPool)
	}
	for _, workerPool := range spec.Workers {
		workerPool.ControlPlane = false
		pools = append(pools, workerPool)
	}
	return pools
}

func timestampedName(base string) string {
	return fmt.Sprintf("%s-%s", base, time.Now().Format("20060102-150405"))
}

func parseUUIDs(ss []string) ([]uuid.UUID, error) {
	out := make([]uuid.UUID, 0, len(ss))
	for _, s := range ss {
		u, err := uuid.Parse(s)
		if err != nil {
			return nil, fmt.Errorf("parsing UUID %q: %w", s, err)
		}
		out = append(out, u)
	}
	return out, nil
}

// setMapPath walks the nested map[string]interface{} along keys (asserting each
// intermediate level) and assigns value at the final key.
func setMapPath(root map[string]any, value any, keys ...string) error {
	if len(keys) == 0 {
		return fmt.Errorf("no keys provided")
	}
	cur := root
	for _, k := range keys[:len(keys)-1] {
		next, ok := cur[k].(map[string]any)
		if !ok {
			return fmt.Errorf("key %q is not a nested object", k)
		}
		cur = next
	}
	cur[keys[len(keys)-1]] = value
	return nil
}
