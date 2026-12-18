// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

const isolatedControlPlanePatchesDirectory = "/var/lib/nvke/control-plane-bootstrap/patches"

// isolatedKubeletPatch is applied to the kubelet on the control-plane host.
// Kubeadm uploads the unpatched base KubeletConfiguration for worker joins.
func isolatedKubeletPatch() File {
	return File{
		Path:  isolatedControlPlanePatchesDirectory + "/kubeletconfiguration1+merge.yaml",
		Mode:  0o644,
		Owner: defaultPrerequisiteFileOwner,
		Content: []byte(`apiVersion: kubelet.config.k8s.io/v1beta1
kind: KubeletConfiguration
address: 127.0.0.1
authentication:
  anonymous:
    enabled: false
  webhook:
    enabled: false
authorization:
  mode: AlwaysAllow
readOnlyPort: 0
registerNode: false
serverTLSBootstrap: false
`),
	}
}
