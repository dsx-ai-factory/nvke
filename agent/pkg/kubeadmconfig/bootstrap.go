// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"strconv"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/version"
	apiserverv1 "k8s.io/apiserver/pkg/apis/apiserver/v1"

	pb "github.com/dsx-ai-factory/nvke/agent/pkg/agent/proto"
)

// RenderControlPlaneBootstrap renders kubeadm artifacts from the typed inputs
// for a control-plane host. The agent configures API encryption
// separately before starting the static Pods.
func RenderControlPlaneBootstrap(bootstrap *pb.ControlPlaneBootstrap) (*BootstrapArtifacts, error) {
	return renderControlPlaneBootstrap(bootstrap, false, "")
}

// RenderControlPlaneJoin renders the init phases used by a control-plane
// join. initialCluster is the current etcd membership, including the joining
// learner. It can be empty when rendering the certificate preparation phases.
func RenderControlPlaneJoin(bootstrap *pb.ControlPlaneBootstrap, initialCluster string) (*BootstrapArtifacts, error) {
	return renderControlPlaneBootstrap(bootstrap, true, initialCluster)
}

func renderControlPlaneBootstrap(bootstrap *pb.ControlPlaneBootstrap, joining bool, initialCluster string) (*BootstrapArtifacts, error) {
	cluster, host := bootstrap.GetCluster(), bootstrap.GetHost()
	if cluster == nil || host == nil {
		return nil, errors.New("cluster and host settings are required")
	}
	mode := cluster.GetMode()
	if mode != pb.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_ISOLATED &&
		mode != pb.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_REGISTERED {
		return nil, errors.New("bootstrap requires isolated or registered control-plane mode")
	}
	if id, err := uuid.Parse(cluster.GetClusterId()); err != nil || id == uuid.Nil {
		return nil, errors.New("cluster_id must be a non-nil UUID")
	}
	if err := validateBootstrapAddressing(cluster, host); err != nil {
		return nil, err
	}
	if _, err := version.ParseSemantic(cluster.GetKubernetesVersion()); err != nil {
		return nil, errors.New("kubernetes_version must be a semantic version")
	}
	containerMode, err := bootstrapContainerMode(host.GetEnvironment())
	if err != nil {
		return nil, err
	}
	auth, err := bootstrapAuthentication(cluster.GetAuthenticationConfigurationJson())
	if err != nil {
		return nil, err
	}

	args := cluster.GetComponentArguments()
	config := InitConfig{
		NodeIP:               host.GetAdvertiseAddress(),
		APIServerEndpoint:    cluster.GetApiEndpoint(),
		NodeName:             host.GetName(),
		KubernetesVersion:    cluster.GetKubernetesVersion(),
		PodSubnet:            cluster.GetPodNetworkCidr(),
		ServiceSubnet:        cluster.GetServiceCidr(),
		ImageRepository:      cluster.GetImageRepository(),
		SkipKubeProxy:        cluster.GetSkipKubeProxy(),
		EnableEncryption:     bootstrap.GetApiEncryption() != nil,
		KubeadmContainerMode: containerMode,
		SystemReservedMemory: host.GetSystemReservedMemory(),
		KubeReservedMemory:   host.GetKubeReservedMemory(),
		AuthenticationConfig: auth,
		ExtraArgs: ExtraArgs{
			APIServer:         args.GetApiServer(),
			ControllerManager: args.GetControllerManager(),
			Scheduler:         args.GetScheduler(),
		},
		IsolatedControlPlane: mode == pb.ControlPlaneBootstrapMode_CONTROL_PLANE_BOOTSTRAP_MODE_ISOLATED,
		joiningControlPlane:  joining,
		etcdInitialCluster:   initialCluster,
	}
	return config.Render()
}

func validateBootstrapAddressing(cluster *pb.ControlPlaneCluster, host *pb.ControlPlaneHost) error {
	if len(validation.IsDNS1123Subdomain(host.GetName())) != 0 {
		return errors.New("host name must be a DNS subdomain")
	}
	address, err := netip.ParseAddr(host.GetAdvertiseAddress())
	if err != nil || address.Zone() != "" || address.IsUnspecified() {
		return errors.New("advertise_address must be a specific node IP address")
	}
	name, port, err := net.SplitHostPort(cluster.GetApiEndpoint())
	if err != nil || name == "" {
		return errors.New("api_endpoint must contain a host and port")
	}
	if value, err := strconv.ParseUint(port, 10, 16); err != nil || value == 0 {
		return errors.New("api_endpoint must contain a valid port")
	}
	return nil
}

func bootstrapContainerMode(environment pb.ControlPlaneHostEnvironment) (bool, error) {
	switch environment {
	case pb.ControlPlaneHostEnvironment_CONTROL_PLANE_HOST_ENVIRONMENT_UNSPECIFIED,
		pb.ControlPlaneHostEnvironment_CONTROL_PLANE_HOST_ENVIRONMENT_NATIVE:
		return false, nil
	case pb.ControlPlaneHostEnvironment_CONTROL_PLANE_HOST_ENVIRONMENT_CONTAINER:
		return true, nil
	default:
		return false, errors.New("unsupported control-plane host environment")
	}
}

func bootstrapAuthentication(data []byte) (*OIDCAuthenticationConfig, error) {
	if len(data) == 0 {
		return nil, nil
	}

	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var config *OIDCAuthenticationConfig
	if err := decoder.Decode(&config); err != nil || config == nil {
		return nil, errors.New("authentication_configuration_json must be a valid AuthenticationConfiguration object")
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("authentication_configuration_json must contain one object")
	}
	if config.Kind != "" && config.Kind != authenticationConfigurationKind {
		return nil, errors.New("unexpected authentication configuration kind")
	}
	if config.APIVersion != "" && config.APIVersion != apiserverv1.SchemeGroupVersion.String() {
		return nil, errors.New("unsupported authentication configuration API version")
	}

	// The renderer owns the anonymous probe and discovery policy.
	if len(config.JWT) == 0 {
		return nil, nil
	}
	config.Anonymous = nil
	return config, nil
}
