// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
)

func TestJoinConfigProvisioningTaint(t *testing.T) {
	worker := "kubeadm join api.example.test:6443 --token example-token --discovery-token-ca-cert-hash sha256:example"
	taint := constants.NodeTaintProvisioning()

	tests := []struct {
		name         string
		command      string
		wantTaints   []corev1.Taint
		controlPlane bool
		relay        bool
	}{
		{
			name:    "worker registers with provisioning taint",
			command: worker,
			wantTaints: []corev1.Taint{{
				Key: taint.Key, Value: taint.Value, Effect: corev1.TaintEffect(taint.Effect),
			}},
		},
		{
			name:         "control plane retains its kubeadm taints",
			command:      worker + " --control-plane --certificate-key example-key",
			controlPlane: true,
		},
		{
			name:         "sealed control plane uses token-only command",
			command:      worker,
			controlPlane: true,
			relay:        true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config, err := NewJoinConfigFromString("192.0.2.10", "node-1", tt.command, tt.controlPlane, tt.relay)
			require.NoError(t, err)
			assert.Equal(t, tt.wantTaints, config.NodeTaints)
		})
	}
}
