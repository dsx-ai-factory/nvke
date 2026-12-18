// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	corev1 "k8s.io/api/core/v1"

	renderer "github.com/dsx-ai-factory/nvke/agent/pkg/kubeadmconfig"

	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
)

const (
	EtcdQuotaBackendBytes            = renderer.EtcdQuotaBackendBytes
	DefaultSecondaryNodeEvictionRate = renderer.DefaultSecondaryNodeEvictionRate
	DefaultLargeClusterSizeThreshold = renderer.DefaultLargeClusterSizeThreshold
	OIDCAuthConfigPath               = renderer.OIDCAuthConfigPath
	AuthConfigFlagName               = renderer.AuthConfigFlagName
	AuthConfigVolumeName             = renderer.AuthConfigVolumeName
)

type (
	InitConfig = renderer.InitConfig
	JoinConfig = renderer.JoinConfig
	ExtraArgs  = renderer.ExtraArgs
	File       = renderer.File
)

// NewJoinConfigFromString parses a kubeadm join string and applies the NVKE
// controller's provisioning taint to workers.
func NewJoinConfigFromString(nodeIP, nodeName, joinString string, controlPlane, relaySharedMaterial bool) (*JoinConfig, error) {
	config, err := renderer.NewJoinConfigFromString(nodeIP, nodeName, joinString, controlPlane, relaySharedMaterial)
	if err != nil {
		return nil, err
	}
	if !config.ControlPlane {
		taint := constants.NodeTaintProvisioning()
		config.NodeTaints = []corev1.Taint{{
			Key: taint.Key, Value: taint.Value, Effect: corev1.TaintEffect(taint.Effect),
		}}
	}
	return config, nil
}

// ValidateExtraArgs checks operator overrides against the renderer's flag policy.
func ValidateExtraArgs(kubernetesVersion string, args ExtraArgs) error {
	return renderer.ValidateExtraArgs(kubernetesVersion, args)
}

// BuildAnonymousAuthenticationConfig returns the default API server probe policy.
func BuildAnonymousAuthenticationConfig(kubernetesVersion string) *OIDCAuthenticationConfig {
	return renderer.BuildAnonymousAuthenticationConfig(kubernetesVersion)
}

// GenerateAPIServerAuthenticationConfig renders the on-node authentication file.
func GenerateAPIServerAuthenticationConfig(config *OIDCAuthenticationConfig, kubernetesVersion string) (File, error) {
	return renderer.GenerateAPIServerAuthenticationConfig(config, kubernetesVersion)
}
