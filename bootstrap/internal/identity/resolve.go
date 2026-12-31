// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package identity

import (
	"errors"
	"fmt"
	"path"

	bootstrapv1 "github.com/dsx-ai-factory/nvke/bootstrap/api/v1alpha1"
)

// BootstrapCredential describes how kubelet authenticates its initial TLS
// bootstrap CSR, plus any node-side files and commands required before kubelet starts.
type BootstrapCredential struct {
	KubeconfigPath    string
	CleanupKubeconfig bool
	Files             []bootstrapv1.File
	PreJoinCommands   []string
}

// Resolve translates NVKEConfig.spec.bootstrapIdentity into the kubelet bootstrap
// credential and any host-agent setup needed before kubelet starts.
func Resolve(nvkeConfig *bootstrapv1.NVKEConfig) (BootstrapCredential, error) {
	switch nvkeConfig.Spec.BootstrapIdentity.Type {
	case bootstrapv1.BootstrapIdentityTypeExternal:
		return resolveExternal(nvkeConfig)
	default:
		return BootstrapCredential{}, fmt.Errorf("unsupported bootstrapIdentity.type %q", nvkeConfig.Spec.BootstrapIdentity.Type)
	}
}

func resolveExternal(nvkeConfig *bootstrapv1.NVKEConfig) (BootstrapCredential, error) {
	ext := nvkeConfig.Spec.BootstrapIdentity.External
	if ext == nil || ext.BootstrapKubeconfigPath == "" {
		return BootstrapCredential{}, errors.New("spec.bootstrapIdentity.external.bootstrapKubeconfigPath is required when type is External")
	}
	if !path.IsAbs(ext.BootstrapKubeconfigPath) {
		return BootstrapCredential{}, fmt.Errorf("spec.bootstrapIdentity.external.bootstrapKubeconfigPath %q must be an absolute path", ext.BootstrapKubeconfigPath)
	}
	return BootstrapCredential{
		KubeconfigPath: ext.BootstrapKubeconfigPath,
	}, nil
}
