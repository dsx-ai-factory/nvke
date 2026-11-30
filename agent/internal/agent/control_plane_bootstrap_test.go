// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSetEtcdJoinArgs(t *testing.T) {
	tests := []struct {
		name        string
		config      string
		wantErr     bool
		wantInitial int
	}{
		{
			name: "replaces a stale initial-cluster and keeps other args",
			config: "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n---\n" +
				"apiVersion: kubeadm.k8s.io/v1beta4\nkind: ClusterConfiguration\netcd:\n  local:\n    extraArgs:\n" +
				"    - name: quota-backend-bytes\n      value: \"1\"\n    - name: initial-cluster\n      value: old\n",
			wantInitial: 1,
		},
		{
			name:    "fails without a ClusterConfiguration",
			config:  "apiVersion: kubeadm.k8s.io/v1beta4\nkind: InitConfiguration\n",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, controlPlaneBootstrapConfigPath)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(tt.config), 0o600))

			err := (&NodeAgentServer{RootPath: root}).setEtcdJoinArgs("cp-1=https://10.0.0.1:2380,cp-2=https://10.0.0.2:2380")
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			got, _ := os.ReadFile(path)
			assert.Equal(t, tt.wantInitial, strings.Count(string(got), "name: initial-cluster\n"))
			assert.Contains(t, string(got), "value: cp-1=https://10.0.0.1:2380,cp-2=https://10.0.0.2:2380")
			assert.Contains(t, string(got), "name: quota-backend-bytes")
			assert.Contains(t, string(got), "value: existing")
			assert.Contains(t, string(got), "kind: InitConfiguration")
		})
	}
}
