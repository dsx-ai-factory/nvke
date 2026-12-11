// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sitespec

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/utils/ptr"
)

func TestLoad_HostCustomization(t *testing.T) {
	tests := []struct {
		name    string
		block   string
		want    *HostCustomization
		wantKey string
	}{
		{
			name: "files and commands",
			block: `  hostCustomization:
    preBootstrap:
      files:
        - path: /etc/example.conf
          content: "x"
          owner: root:root
          permissions: "0644"
      commands:
        - "true"
`,
			want: &HostCustomization{PreBootstrap: &HostCustomizationStep{
				Files:    []HostCustomizationFile{{Path: "/etc/example.conf", Content: ptr.To("x"), Owner: "root:root", Permissions: "0644"}},
				Commands: []string{"true"},
			}},
		},
		{
			name: "files only",
			block: `  hostCustomization:
    preBootstrap:
      files:
        - path: /etc/example.conf
          content: "x"
          owner: root:root
          permissions: "0600"
`,
			want: &HostCustomization{PreBootstrap: &HostCustomizationStep{
				Files: []HostCustomizationFile{{Path: "/etc/example.conf", Content: ptr.To("x"), Owner: "root:root", Permissions: "0600"}},
			}},
		},
		{
			name: "commands only",
			block: `  hostCustomization:
    preBootstrap:
      commands:
        - "true"
`,
			want: &HostCustomization{PreBootstrap: &HostCustomizationStep{Commands: []string{"true"}}},
		},
		{
			name: "multi-line content keeps its newlines",
			block: `  hostCustomization:
    preBootstrap:
      files:
        - path: /etc/example.conf
          owner: root:root
          permissions: "0644"
          content: |
            line one
            line two
`,
			want: &HostCustomization{PreBootstrap: &HostCustomizationStep{
				Files: []HostCustomizationFile{{Path: "/etc/example.conf", Content: ptr.To("line one\nline two\n"), Owner: "root:root", Permissions: "0644"}},
			}},
		},
		{
			name: "empty preBootstrap",
			block: `  hostCustomization:
    preBootstrap: {}
`,
		},
		{
			name: "empty hostCustomization",
			block: `  hostCustomization: {}
`,
		},
		{
			name: "not set",
		},
		{
			name: "unsupported step",
			block: `  hostCustomization:
    postBootstrap:
      commands:
        - "true"
`,
			wantKey: "postbootstrap",
		},
		{
			name: "unknown key under preBootstrap",
			block: `  hostCustomization:
    preBootstrap:
      command:
        - "true"
`,
			wantKey: "command",
		},
		{
			name: "unknown key under a file",
			block: `  hostCustomization:
    preBootstrap:
      files:
        - path: /etc/example.conf
          content: "x"
          owner: root:root
          permissions: "0644"
          mode: "0644"
`,
			wantKey: "mode",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inv, err := Load(writeTemp(t, loadBalancerSpecYAML(1, tc.block)))
			if tc.wantKey != "" {
				if err == nil {
					t.Fatal("Load accepted an unknown key, want an error")
				}
				if !strings.Contains(err.Error(), "invalid keys") || !strings.Contains(err.Error(), tc.wantKey) {
					t.Errorf("error %q does not report %q as an invalid key", err, tc.wantKey)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if !reflect.DeepEqual(inv.Cluster.HostCustomization, tc.want) {
				t.Errorf("Cluster.HostCustomization = %+v, want %+v", inv.Cluster.HostCustomization, tc.want)
			}
		})
	}
}

func TestValidate_HostCustomization(t *testing.T) {
	tests := []struct {
		name    string
		cluster func(c *Cluster)
		step    *HostCustomizationStep
		hc      *HostCustomization
		wantErr []string
	}{
		// Valid shapes
		{
			name: "not set",
		},
		{
			name: "an empty hostCustomization",
			hc:   &HostCustomization{},
		},
		{
			name: "files and commands",
			step: &HostCustomizationStep{
				Files:    []HostCustomizationFile{validHostCustomizationFile()},
				Commands: []string{"sed -i 's/written/edited/' /etc/nvke-e2e/host-customization.conf"},
			},
		},
		{
			name: "files only",
			step: &HostCustomizationStep{Files: []HostCustomizationFile{validHostCustomizationFile()}},
		},
		{
			name: "commands only",
			step: &HostCustomizationStep{Commands: []string{"true"}},
		},
		{
			name: "an empty step",
			step: &HostCustomizationStep{},
		},
		{
			name: "permissions without the leading zero",
			step: oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Permissions = "644" }),
		},
		{
			name: "a path that is cleaned",
			step: oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/etc/nvke-e2e/../nvke-e2e/host-customization.conf" }),
		},
		{
			name: "the limits themselves",
			step: &HostCustomizationStep{
				Files:    manyHostCustomizationFiles(32),
				Commands: manyHostCustomizationCommands(32, strings.Repeat("a", 4096)),
			},
		},
		{
			name: "a path of 512 characters",
			step: oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/" + strings.Repeat("a", 511) }),
		},
		{
			name: "content of 10240 characters",
			step: oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Content = ptr.To(strings.Repeat("a", 10240)) }),
		},
		{
			name: "empty content",
			step: oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Content = ptr.To("") }),
		},
		{
			name: "a multi-byte path counts characters, not bytes",
			step: oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/" + strings.Repeat("é", 511) }),
		},
		{
			name: "a multi-byte command counts characters, not bytes",
			step: &HostCustomizationStep{Commands: []string{strings.Repeat("é", 4096)}},
		},

		// Invalid files
		{
			name:    "missing path",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "" }),
			wantErr: []string{"files[0].path is required"},
		},
		{
			name:    "relative path",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "etc/x.conf" }),
			wantErr: []string{"files[0].path", "must be absolute"},
		},
		{
			name:    "path over 512 characters",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/" + strings.Repeat("a", 512) }),
			wantErr: []string{"files[0].path is longer than 512"},
		},
		{
			name:    "content over 10240 characters",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Content = ptr.To(strings.Repeat("a", 10241)) }),
			wantErr: []string{"files[0].content is longer than 10240"},
		},
		{
			name:    "omitted content",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Content = nil }),
			wantErr: []string{"files[0].content is required"},
		},
		{
			name:    "owner without a group",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Owner = "root" }),
			wantErr: []string{"files[0].owner must use user:group"},
		},
		{
			name:    "owner with an empty user",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Owner = ":root" }),
			wantErr: []string{"files[0].owner must use user:group"},
		},
		{
			name:    "owner with an empty group",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Owner = "root:" }),
			wantErr: []string{"files[0].owner must use user:group"},
		},
		{
			name:    "owner with a third part",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Owner = "root:root:x" }),
			wantErr: []string{"files[0].owner must use user:group"},
		},
		{
			name:    "missing owner",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Owner = "" }),
			wantErr: []string{"files[0].owner must use user:group"},
		},
		{
			name:    "missing permissions",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Permissions = "" }),
			wantErr: []string{"files[0].permissions"},
		},
		{
			name:    "symbolic permissions",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Permissions = "rw-r--r--" }),
			wantErr: []string{"files[0].permissions"},
		},
		{
			name:    "permissions with a digit over 7",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Permissions = "0999" }),
			wantErr: []string{"files[0].permissions"},
		},
		{
			name:    "permissions over 0777",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Permissions = "4755" }),
			wantErr: []string{"files[0].permissions"},
		},
		{
			name:    "permissions of 000",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Permissions = "000" }),
			wantErr: []string{"files[0].permissions"},
		},
		{
			name:    "permissions of 0000",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Permissions = "0000" }),
			wantErr: []string{"files[0].permissions"},
		},
		{
			name:    "duplicate paths",
			step:    &HostCustomizationStep{Files: []HostCustomizationFile{validHostCustomizationFile(), validHostCustomizationFile()}},
			wantErr: []string{"files[1].path", "already used by", "files[0]"},
		},
		{
			name: "duplicate paths after cleaning",
			step: &HostCustomizationStep{Files: []HostCustomizationFile{
				validHostCustomizationFile(),
				func() HostCustomizationFile {
					f := validHostCustomizationFile()
					f.Path = "/etc/nvke-e2e/./host-customization.conf"
					return f
				}(),
			}},
			wantErr: []string{"files[1].path", "already used by"},
		},
		{
			name:    "more than 32 files",
			step:    &HostCustomizationStep{Files: manyHostCustomizationFiles(33)},
			wantErr: []string{"files has 33 entries"},
		},
		{
			name: "every bad file is reported",
			step: &HostCustomizationStep{Files: []HostCustomizationFile{
				{Path: "relative", Content: ptr.To("x"), Owner: "root:root", Permissions: "0644"},
				{Path: "/etc/ok.conf", Content: ptr.To("x"), Owner: "root", Permissions: "0644"},
			}},
			wantErr: []string{"files[0].path", "files[1].owner"},
		},

		// Invalid commands
		{
			name:    "blank command",
			step:    &HostCustomizationStep{Commands: []string{"true", "   "}},
			wantErr: []string{"commands[1] must not be blank"},
		},
		{
			name:    "empty command",
			step:    &HostCustomizationStep{Commands: []string{""}},
			wantErr: []string{"commands[0] must not be blank"},
		},
		{
			name:    "command over 4096 characters",
			step:    &HostCustomizationStep{Commands: []string{strings.Repeat("a", 4097)}},
			wantErr: []string{"commands[0] is longer than 4096"},
		},
		{
			name:    "more than 32 commands",
			step:    &HostCustomizationStep{Commands: manyHostCustomizationCommands(33, "true")},
			wantErr: []string{"commands has 33 entries"},
		},

		// NUL characters, which the API rejects too
		{
			name:    "NUL in a path",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/etc/a\x00b" }),
			wantErr: []string{"files[0].path must not contain a NUL character"},
		},
		{
			name:    "NUL in content",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Content = ptr.To("A\x00B") }),
			wantErr: []string{"files[0].content must not contain a NUL character"},
		},
		{
			name:    "NUL in an owner",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Owner = "root:ro\x00ot" }),
			wantErr: []string{"files[0].owner must not contain a NUL character"},
		},
		{
			name:    "NUL in a command",
			step:    &HostCustomizationStep{Commands: []string{"true", "echo hi\x00there"}},
			wantErr: []string{"commands[1] must not contain a NUL character"},
		},

		// Paths NVKE always writes
		{
			name:    "kubelet patch in the kubeadm request",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/etc/kubernetes/patches/kubeletconfiguration0+merge.yaml" }),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name: "kube-apiserver patch in the kubeadm request",
			step: oneHostCustomizationFile(func(f *HostCustomizationFile) {
				f.Path = "/etc/kubernetes/patches/kube-apiserver-base-graceful-shutdown+merge.yaml"
			}),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name:    "audit policy in the kubeadm request",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/etc/kubernetes/policies/audit-policy.yaml" }),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name:    "AuthenticationConfig in the kubeadm request",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/etc/kubernetes/oidc/auth-config.yaml" }),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name:    "etcd encryption config",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/etc/kubernetes/kube-api-encryption/encryption-config.yaml" }),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name:    "SPIRE agent config",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/etc/spire-agent/agent.conf" }),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name:    "SPIRE trust bundle",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/etc/spire-agent/initial-trust-bundle.pem" }),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name:    "a managed path is matched after cleaning",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/etc/spire-agent/../spire-agent/agent.conf" }),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name:    "SPIRE agent config with an external load balancer",
			cluster: useLoadBalancer(externalLB("10.0.0.5")),
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/etc/spire-agent/agent.conf" }),
			wantErr: []string{"is managed by NVKE"},
		},

		// The kube-vip files are managed only while NVKE configures kube-vip
		{
			name:    "kube-vip manifest with the deprecated controlPlaneVIP",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = kubeVIPManifestPath }),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name:    "kube-vip config with the deprecated controlPlaneVIP",
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = kubeVIPConfigPath }),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name:    "kube-vip manifest with loadBalancer.kubeVIP",
			cluster: useLoadBalancer(kubeVIPLB("10.0.0.5")),
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = kubeVIPManifestPath }),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name:    "kube-vip config with loadBalancer.kubeVIP",
			cluster: useLoadBalancer(kubeVIPLB("10.0.0.5")),
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = kubeVIPConfigPath }),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name:    "a kube-vip path that is cleaned into the manifest",
			cluster: useLoadBalancer(kubeVIPLB("10.0.0.5")),
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/tmp/../etc/kubernetes/manifests/kube-vip.yaml" }),
			wantErr: []string{"is managed by NVKE"},
		},
		{
			name:    "kube-vip manifest with loadBalancer.external",
			cluster: useLoadBalancer(externalLB("10.0.0.5")),
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = kubeVIPManifestPath }),
		},
		{
			name:    "kube-vip config with loadBalancer.external",
			cluster: useLoadBalancer(externalLB("10.0.0.5")),
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = kubeVIPConfigPath }),
		},
		{
			name: "kube-vip manifest with loadBalancer.firstMachineIP",
			cluster: func(c *Cluster) {
				useLoadBalancer(firstMachineIPLB())(c)
				c.Nodes = c.Nodes[:1]
			},
			step: oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = kubeVIPManifestPath }),
		},
		{
			name: "kube-vip manifest with no endpoint on a single node",
			cluster: func(c *Cluster) {
				c.ControlPlaneVIP = ""
				c.Nodes = c.Nodes[:1]
			},
			step: oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = kubeVIPManifestPath }),
		},
		{
			name:    "other kubernetes files are not managed",
			cluster: useLoadBalancer(kubeVIPLB("10.0.0.5")),
			step:    oneHostCustomizationFile(func(f *HostCustomizationFile) { f.Path = "/etc/kubernetes/manifests/my-pod.yaml" }),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			spec := baseSpec(t)
			if tc.cluster != nil {
				tc.cluster(&spec.Cluster)
			}
			spec.Cluster.HostCustomization = tc.hc
			if tc.step != nil {
				spec.Cluster.HostCustomization = &HostCustomization{PreBootstrap: tc.step}
			}

			err := spec.Validate()

			if len(tc.wantErr) == 0 {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate accepted the spec, want an error containing %q", tc.wantErr)
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
			if !strings.Contains(err.Error(), pathPreBootstrap) {
				t.Errorf("error %q does not name %s", err, pathPreBootstrap)
			}
		})
	}
}

func TestCluster_kubeVIPManaged(t *testing.T) {
	tests := []struct {
		name string
		vip  string
		lb   *LoadBalancer
		want bool
	}{
		{name: "nothing set"},
		{name: "the deprecated controlPlaneVIP", vip: "10.0.0.5", want: true},
		{name: "loadBalancer.kubeVIP", lb: kubeVIPLB("10.0.0.5"), want: true},
		{name: "loadBalancer.external", lb: externalLB("10.0.0.5")},
		{name: "loadBalancer.firstMachineIP", lb: firstMachineIPLB()},
		{name: "a loadBalancer takes the place of controlPlaneVIP", vip: "10.0.0.5", lb: externalLB("10.0.0.6")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := Cluster{ControlPlaneVIP: tc.vip, LoadBalancer: tc.lb}
			if got := c.kubeVIPManaged(); got != tc.want {
				t.Errorf("kubeVIPManaged() = %v, want %v", got, tc.want)
			}
		})
	}
}

func validHostCustomizationFile() HostCustomizationFile {
	return HostCustomizationFile{
		Path:        "/etc/nvke-e2e/host-customization.conf",
		Content:     ptr.To("test-stage=written\n"),
		Owner:       "root:root",
		Permissions: "0644",
	}
}

func oneHostCustomizationFile(mutate func(*HostCustomizationFile)) *HostCustomizationStep {
	f := validHostCustomizationFile()
	mutate(&f)
	return &HostCustomizationStep{Files: []HostCustomizationFile{f}}
}

func useLoadBalancer(lb *LoadBalancer) func(c *Cluster) {
	return func(c *Cluster) {
		c.ControlPlaneVIP = ""
		c.LoadBalancer = lb
	}
}

func manyHostCustomizationFiles(n int) []HostCustomizationFile {
	files := make([]HostCustomizationFile, n)
	for i := range files {
		files[i] = validHostCustomizationFile()
		files[i].Path = "/etc/nvke-e2e/" + strings.Repeat("a", i+1)
	}
	return files
}

func manyHostCustomizationCommands(n int, command string) []string {
	commands := make([]string, n)
	for i := range commands {
		commands[i] = command
	}
	return commands
}
