// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

func TestValidateHostCustomization(t *testing.T) {
	tests := map[string]struct {
		files    []db.HostCustomizationFile
		commands []string
		kubeVIP  bool
		wantErr  string
	}{
		"empty step": {},
		"files and commands": {
			files: []db.HostCustomizationFile{
				{Path: "/etc/motd", Owner: "root:root", Permissions: "0644"},
				{Path: "/opt/a/b", Owner: "root:root", Permissions: "755"},
			},
			commands: []string{"echo hi"},
		},
		"path is cleaned": {
			files: []db.HostCustomizationFile{{Path: "/etc/a/../motd", Owner: "root:root", Permissions: "0644"}},
		},
		"missing path": {
			files:   []db.HostCustomizationFile{{Owner: "root:root", Permissions: "0644"}},
			wantErr: "files[0]: path is required",
		},
		"relative path": {
			files:   []db.HostCustomizationFile{{Path: "etc/motd", Owner: "root:root", Permissions: "0644"}},
			wantErr: "must be absolute",
		},
		"duplicate path": {
			files: []db.HostCustomizationFile{
				{Path: "/etc/motd", Owner: "root:root", Permissions: "0644"},
				{Path: "/etc/./motd", Owner: "root:root", Permissions: "0644"},
			},
			wantErr: "files[1]: duplicate path",
		},
		"kube-vip manifest when NVKE manages kube-vip": {
			files:   []db.HostCustomizationFile{{Path: "/etc/kubernetes/manifests/kube-vip.yaml", Owner: "root:root", Permissions: "0644"}},
			kubeVIP: true,
			wantErr: "managed by NVKE",
		},
		"kube-vip kubeconfig when NVKE manages kube-vip": {
			files:   []db.HostCustomizationFile{{Path: "/etc/kubernetes/kube-vip.conf", Owner: "root:root", Permissions: "0600"}},
			kubeVIP: true,
			wantErr: "managed by NVKE",
		},
		"path that cleans into the kube-vip manifest": {
			files:   []db.HostCustomizationFile{{Path: "/tmp/../etc/kubernetes/manifests/kube-vip.yaml", Owner: "root:root", Permissions: "0644"}},
			kubeVIP: true,
			wantErr: "managed by NVKE",
		},
		"kube-vip manifest with an external load balancer": {
			files: []db.HostCustomizationFile{{Path: "/etc/kubernetes/manifests/kube-vip.yaml", Owner: "root:root", Permissions: "0644"}},
		},
		"other kubernetes files are not policed": {
			files:   []db.HostCustomizationFile{{Path: "/etc/kubernetes/manifests/my-pod.yaml", Owner: "root:root", Permissions: "0644"}},
			kubeVIP: true,
		},
		"spire agent config": {
			files:   []db.HostCustomizationFile{{Path: "/etc/spire-agent/agent.conf", Owner: "root:root", Permissions: "0644"}},
			wantErr: "managed by NVKE",
		},
		"kubelet patch in the kubeadm request": {
			files:   []db.HostCustomizationFile{{Path: "/etc/kubernetes/patches/kubeletconfiguration0+merge.yaml", Owner: "root:root", Permissions: "0644"}},
			wantErr: "managed by NVKE",
		},
		"kube-apiserver patch in the kubeadm request": {
			files:   []db.HostCustomizationFile{{Path: "/etc/kubernetes/patches/kube-apiserver-base-graceful-shutdown+merge.yaml", Owner: "root:root", Permissions: "0644"}},
			wantErr: "managed by NVKE",
		},
		"audit policy in the kubeadm request": {
			files:   []db.HostCustomizationFile{{Path: "/etc/kubernetes/policies/audit-policy.yaml", Owner: "root:root", Permissions: "0644"}},
			wantErr: "managed by NVKE",
		},
		"AuthenticationConfig in the kubeadm request": {
			files:   []db.HostCustomizationFile{{Path: "/etc/kubernetes/oidc/auth-config.yaml", Owner: "root:root", Permissions: "0644"}},
			wantErr: "managed by NVKE",
		},
		"etcd encryption config": {
			files:   []db.HostCustomizationFile{{Path: "/etc/kubernetes/kube-api-encryption/encryption-config.yaml", Owner: "root:root", Permissions: "0600"}},
			wantErr: "managed by NVKE",
		},
		"symbolic permissions": {
			files:   []db.HostCustomizationFile{{Path: "/etc/motd", Owner: "root:root", Permissions: "rw-r--r--"}},
			wantErr: "permissions must be octal",
		},
		"permissions over 0777": {
			files:   []db.HostCustomizationFile{{Path: "/etc/motd", Owner: "root:root", Permissions: "4755"}},
			wantErr: "permissions must be octal",
		},
		"owner without group": {
			files:   []db.HostCustomizationFile{{Path: "/etc/motd", Owner: "root", Permissions: "0644"}},
			wantErr: "owner must use user:group",
		},
		"owner with extra part": {
			files:   []db.HostCustomizationFile{{Path: "/etc/motd", Owner: "root:root:x", Permissions: "0644"}},
			wantErr: "owner must use user:group",
		},
		"blank command": {
			commands: []string{"echo hi", "   "},
			wantErr:  "commands[1] must not be blank",
		},
		"NUL in file content": {
			files:   []db.HostCustomizationFile{{Path: "/etc/motd", Content: "A\x00B", Owner: "root:root", Permissions: "0644"}},
			wantErr: "files[0]: content must not contain a NUL character",
		},
		"NUL in file path": {
			files:   []db.HostCustomizationFile{{Path: "/etc/a\x00b", Owner: "root:root", Permissions: "0644"}},
			wantErr: "files[0]: path must not contain a NUL character",
		},
		"NUL in file owner": {
			files:   []db.HostCustomizationFile{{Path: "/etc/motd", Owner: "root:ro\x00ot", Permissions: "0644"}},
			wantErr: "files[0]: owner must not contain a NUL character",
		},
		"NUL in command": {
			commands: []string{"echo ok", "echo hi\x00there"},
			wantErr:  "commands[1] must not contain a NUL character",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			hc := &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{Files: tt.files, Commands: tt.commands}}

			err := validateHostCustomization(hc, tt.kubeVIP)

			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestValidateHostCustomizationNeverEchoesFileContent(t *testing.T) {
	hc := &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{
		Files: []db.HostCustomizationFile{{Path: "/etc/motd", Content: "s3cret-content", Owner: "root", Permissions: "0644"}},
	}}

	err := validateHostCustomization(hc, false)

	require.Error(t, err)
	require.NotContains(t, err.Error(), "s3cret-content")
}

func TestHostCustomizationAPIConversion(t *testing.T) {
	full := &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{
		Files:    []db.HostCustomizationFile{{Path: "/etc/motd", Content: "hi", Owner: "root:root", Permissions: "0644"}},
		Commands: []string{"echo hi"},
	}}

	tests := map[string]struct {
		in      *db.HostCustomization
		wantAPI *api.HostCustomization
		wantDB  *db.HostCustomization
	}{
		"nil": {
			in:      nil,
			wantAPI: nil,
			wantDB:  nil,
		},
		"empty": {
			in:      &db.HostCustomization{},
			wantAPI: nil,
			wantDB:  nil,
		},
		"files and commands": {
			in: full,
			wantAPI: &api.HostCustomization{PreBootstrap: &api.HostCustomizationStep{
				Files:    []api.HostCustomizationFile{{Path: "/etc/motd", Content: "hi", Owner: "root:root", Permissions: "0644"}},
				Commands: []string{"echo hi"},
			}},
			wantDB: full,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := apiHostCustomizationFromDB(tt.in)

			require.Equal(t, tt.wantAPI, got)
			require.Equal(t, tt.wantDB, dbHostCustomizationFromAPI(got))
		})
	}
}
