// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeSpec(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "spec.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write spec: %v", err)
	}
	return path
}

// TestCreateCmdRequiresFilenameFlag verifies that omitting -f returns an error.
func TestCreateCmdRequiresFilenameFlag(t *testing.T) {
	cmd := NewCreateCmd(clientFnErr)
	cmd.SetOut(os.Stdout)
	cmd.SetErr(os.Stderr)
	if err := cmd.Execute(); err == nil {
		t.Error("expected error when -f is omitted, got nil")
	}
}

// TestCreateCmdStdin verifies that -f - reads the spec from stdin.
func TestCreateCmdStdin(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = w.WriteString(`
name: my-cluster
controlPlaneKubernetesVersion: "1.30.0"
cniPlugin: calico
etcdEncrypted: false
`)
	w.Close()

	cmd := NewCreateCmd(clientFnErr)
	cmd.SetIn(r)
	cmd.SetArgs([]string{"-f", "-"})
	if err := cmd.Execute(); !isNotConfigured(err) {
		t.Errorf("stdin: expected no-site error, got: %v", err)
	}
}

// TestCreateCmdUnknownFieldRejected verifies that a spec with an unknown field
// fails before the API is called.
func TestCreateCmdUnknownFieldRejected(t *testing.T) {
	spec := writeSpec(t, `
name: my-cluster
unknownField: should-fail
`)
	cmd := NewCreateCmd(clientFnErr)
	cmd.SetArgs([]string{"-f", spec})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for unknown field, got nil")
	}
	if isNotConfigured(err) {
		t.Errorf("unknown field should fail before reaching the API, got: %v", err)
	}
}

// TestCreateCmdMalformedYAMLRejected verifies that invalid YAML fails before
// the API is called.
func TestCreateCmdMalformedYAMLRejected(t *testing.T) {
	spec := writeSpec(t, ":\t:")
	cmd := NewCreateCmd(clientFnErr)
	cmd.SetArgs([]string{"-f", spec})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for malformed YAML, got nil")
	}
	if isNotConfigured(err) {
		t.Errorf("malformed YAML should fail before reaching the API, got: %v", err)
	}
}

// TestCreateCmdEmptySpecRejected verifies that an empty spec file fails before
// the API is called.
func TestCreateCmdEmptySpecRejected(t *testing.T) {
	spec := writeSpec(t, "")
	cmd := NewCreateCmd(clientFnErr)
	cmd.SetArgs([]string{"-f", spec})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("expected error for empty spec, got nil")
	}
	if isNotConfigured(err) {
		t.Errorf("empty spec should fail before reaching the API, got: %v", err)
	}
}

func TestCreateClusterPostsTheSpecAndReportsTheID(t *testing.T) {
	fake, clientFn := newFakeCWE(t)

	cmd := NewCreateCmd(clientFn)
	cmd.SetIn(strings.NewReader(`
name: my-cluster
controlPlaneKubernetesVersion: "1.30.0"
cniPlugin: calico
etcdEncrypted: false
controlPlaneConfig:
  desiredCount: 3
  nodeLabels:
    tier: control
nodePools:
  - name: gpu
    nodeNamePrefix: g
    desiredNodeCount: 1
    nodeLabels:
      nvidia.com/gpu.present: "true"
    nodeTaints:
      - key: nvidia.com/gpu
        value: "true"
        effect: NoSchedule
`))
	out, err := run(t, cmd, "-f", "-")
	if err != nil {
		t.Fatalf("create cluster: %v", err)
	}

	if seen := fake.seen(); len(seen) != 1 || seen[0] != "POST /api/clusters" {
		t.Fatalf("requests = %v, want one POST /api/clusters", seen)
	}

	// The fake builds its record from the body it was sent, so this asserts
	// the CLI serialised the spec rather than dropping fields.
	stored := fake.stored()
	if len(stored) != 1 {
		t.Fatalf("fake holds %d clusters, want 1", len(stored))
	}
	if stored[0].Name != "my-cluster" {
		t.Errorf("posted name = %q, want my-cluster", stored[0].Name)
	}
	if stored[0].ControlPlaneKubernetesVersion != "1.30.0" {
		t.Errorf("posted kubernetes version = %q, want 1.30.0", stored[0].ControlPlaneKubernetesVersion)
	}
	if stored[0].CniPlugin != "calico" {
		t.Errorf("posted cni plugin = %q, want calico", stored[0].CniPlugin)
	}

	// Labels and taints are not part of the stored cluster, so assert the wire body.
	var body struct {
		ControlPlaneConfig struct {
			NodeLabels map[string]any `json:"nodeLabels"`
		} `json:"controlPlaneConfig"`
		NodePools []struct {
			NodeLabels map[string]any `json:"nodeLabels"`
			NodeTaints []any          `json:"nodeTaints"`
		} `json:"nodePools"`
	}
	if err := json.Unmarshal(fake.lastRequestBody(), &body); err != nil {
		t.Fatalf("decoding the create body: %v", err)
	}
	if want := map[string]any{"tier": "control"}; !reflect.DeepEqual(body.ControlPlaneConfig.NodeLabels, want) {
		t.Errorf("controlPlaneConfig.nodeLabels = %v, want %v", body.ControlPlaneConfig.NodeLabels, want)
	}
	if len(body.NodePools) != 1 {
		t.Fatalf("nodePools = %d, want 1", len(body.NodePools))
	}
	if want := map[string]any{"nvidia.com/gpu.present": "true"}; !reflect.DeepEqual(body.NodePools[0].NodeLabels, want) {
		t.Errorf("nodePools[0].nodeLabels = %v, want %v", body.NodePools[0].NodeLabels, want)
	}
	wantTaints := []any{map[string]any{"key": "nvidia.com/gpu", "value": "true", "effect": "NoSchedule"}}
	if !reflect.DeepEqual(body.NodePools[0].NodeTaints, wantTaints) {
		t.Errorf("nodePools[0].nodeTaints = %v, want %v", body.NodePools[0].NodeTaints, wantTaints)
	}

	if !strings.Contains(out, `"my-cluster" created`) {
		t.Errorf("output does not confirm creation:\n%s", out)
	}
	if !strings.Contains(out, stored[0].ID.String()) {
		t.Errorf("output omits the new cluster id:\n%s", out)
	}
}

// TestCreateClusterSendsNicoBootstrapInputs verifies that bootstrap inputs on
// the NICo control plane and on a NICo node pool reach the wire as written.
func TestCreateClusterSendsNicoBootstrapInputs(t *testing.T) {
	fake, clientFn := newFakeCWE(t)

	cmd := NewCreateCmd(clientFn)
	cmd.SetIn(strings.NewReader(`
name: my-cluster
controlPlaneKubernetesVersion: "1.37.4"
controlPlaneConfig:
  desiredCount: 3
  nico:
    ipxeScript: "#!ipxe\nboot cp\n"
    bootstrapFiles: [{path: /etc/cp.conf, content: cp}]
    preBootstrapCommands: [echo cp-pre]
    postBootstrapCommands: [echo cp-post]
nodePools:
  - name: gpu
    nodeNamePrefix: g
    desiredNodeCount: 1
    nico:
      ipxeScript: "#!ipxe\nboot pool\n"
      bootstrapFiles: [{path: /etc/pool.conf, content: pool}]
      preBootstrapCommands: [echo pool-pre]
      postBootstrapCommands: [echo pool-post]
`))
	if _, err := run(t, cmd, "-f", "-"); err != nil {
		t.Fatalf("create cluster: %v", err)
	}

	var body struct {
		ControlPlaneConfig struct {
			Nico map[string]any `json:"nico"`
		} `json:"controlPlaneConfig"`
		NodePools []struct {
			Nico map[string]any `json:"nico"`
		} `json:"nodePools"`
	}
	if err := json.Unmarshal(fake.lastRequestBody(), &body); err != nil {
		t.Fatalf("decoding the create body: %v", err)
	}
	if len(body.NodePools) != 1 {
		t.Fatalf("nodePools = %d, want 1", len(body.NodePools))
	}
	for _, tc := range []struct {
		name, ipxe, path, content, pre, post string
		nico                                 map[string]any
	}{
		{"controlPlaneConfig.nico", "#!ipxe\nboot cp\n", "/etc/cp.conf", "cp", "echo cp-pre", "echo cp-post", body.ControlPlaneConfig.Nico},
		{"nodePools[0].nico", "#!ipxe\nboot pool\n", "/etc/pool.conf", "pool", "echo pool-pre", "echo pool-post", body.NodePools[0].Nico},
	} {
		if tc.nico["ipxeScript"] != tc.ipxe {
			t.Errorf("%s.ipxeScript = %#v, want %q", tc.name, tc.nico["ipxeScript"], tc.ipxe)
		}
		if want := []any{map[string]any{"path": tc.path, "content": tc.content}}; !reflect.DeepEqual(tc.nico["bootstrapFiles"], want) {
			t.Errorf("%s.bootstrapFiles = %#v, want %#v", tc.name, tc.nico["bootstrapFiles"], want)
		}
		if want := []any{tc.pre}; !reflect.DeepEqual(tc.nico["preBootstrapCommands"], want) {
			t.Errorf("%s.preBootstrapCommands = %#v, want %#v", tc.name, tc.nico["preBootstrapCommands"], want)
		}
		if want := []any{tc.post}; !reflect.DeepEqual(tc.nico["postBootstrapCommands"], want) {
			t.Errorf("%s.postBootstrapCommands = %#v, want %#v", tc.name, tc.nico["postBootstrapCommands"], want)
		}
	}
}

func TestCreateClusterIncludesEndpoint(t *testing.T) {
	tests := []struct {
		name    string
		vip     string
		block   string
		wantVIP any
		wantLB  any
	}{
		{
			name:   "external",
			block:  "    external:\n      host: 10.0.0.101\n",
			wantLB: map[string]any{"external": map[string]any{"host": "10.0.0.101"}},
		},
		{
			name:   "kubeVIP",
			block:  "    kubeVIP:\n      vip: 10.0.0.102\n",
			wantLB: map[string]any{"kubeVIP": map[string]any{"vip": "10.0.0.102"}},
		},
		{
			name:   "firstMachineIP",
			block:  "    firstMachineIP: {}\n",
			wantLB: map[string]any{"firstMachineIP": map[string]any{}},
		},
		{
			name:    "deprecated controlPlaneVIP only",
			vip:     "10.0.0.100",
			wantVIP: "10.0.0.100",
		},
		{
			name:    "controlPlaneVIP equal to the kubeVIP address",
			vip:     "10.0.0.102",
			block:   "    kubeVIP:\n      vip: 10.0.0.102\n",
			wantVIP: "10.0.0.102",
			wantLB:  map[string]any{"kubeVIP": map[string]any{"vip": "10.0.0.102"}},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake, clientFn := newFakeCWE(t)

			cmd := NewCreateCmd(clientFn)
			cmd.SetIn(strings.NewReader(createSpec(tc.vip, tc.block)))
			if _, err := run(t, cmd, "-f", "-"); err != nil {
				t.Fatalf("create cluster: %v", err)
			}

			var body struct {
				ControlPlaneVIP    any `json:"controlPlaneVIP"`
				ControlPlaneConfig struct {
					LoadBalancer any `json:"loadBalancer"`
				} `json:"controlPlaneConfig"`
			}
			if err := json.Unmarshal(fake.lastRequestBody(), &body); err != nil {
				t.Fatalf("decoding the create body: %v", err)
			}
			if !reflect.DeepEqual(body.ControlPlaneVIP, tc.wantVIP) {
				t.Errorf("body controlPlaneVIP = %v, want %v", body.ControlPlaneVIP, tc.wantVIP)
			}
			if !reflect.DeepEqual(body.ControlPlaneConfig.LoadBalancer, tc.wantLB) {
				t.Errorf("controlPlaneConfig.loadBalancer = %v, want %v", body.ControlPlaneConfig.LoadBalancer, tc.wantLB)
			}
		})
	}
}

func TestCreateClusterRejectsUnknownLoadBalancerKeys(t *testing.T) {
	tests := []struct {
		name    string
		block   string
		wantKey string
	}{
		{
			name:    "under external",
			block:   "    external:\n      host: 10.0.0.101\n      port: 6443\n",
			wantKey: "port",
		},
		{
			name:    "under kubeVIP",
			block:   "    kubeVIP:\n      vip: 10.0.0.102\n      vipp: 10.0.0.103\n",
			wantKey: "vipp",
		},
		{
			name:    "an unknown option",
			block:   "    typo:\n      host: 10.0.0.101\n",
			wantKey: "typo",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake, clientFn := newFakeCWE(t)

			cmd := NewCreateCmd(clientFn)
			cmd.SetIn(strings.NewReader(createSpec("", tc.block)))
			_, err := run(t, cmd, "-f", "-")
			if err == nil {
				t.Fatal("create cluster accepted an unknown loadBalancer key; want error")
			}
			if !strings.Contains(err.Error(), tc.wantKey) {
				t.Errorf("error %q does not name the unknown key %q", err, tc.wantKey)
			}
			if seen := fake.seen(); len(seen) != 0 {
				t.Errorf("requests = %v, want none: the spec must fail before reaching the API", seen)
			}
		})
	}
}

func TestCreateClusterCarriesTheHostCustomization(t *testing.T) {
	tests := []struct {
		name  string
		block string
		want  any
	}{
		{
			name:  "files and commands",
			block: hostCustomizationBlock,
			want:  hostCustomizationWire,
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
			want: map[string]any{"preBootstrap": map[string]any{"files": []any{
				map[string]any{"path": "/etc/example.conf", "content": "x", "owner": "root:root", "permissions": "0600"},
			}}},
		},
		{
			name: "commands only",
			block: `  hostCustomization:
    preBootstrap:
      commands:
        - "true"
        - "echo hi"
`,
			want: map[string]any{"preBootstrap": map[string]any{"commands": []any{"true", "echo hi"}}},
		},
		{
			name: "left out",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fake, clientFn := newFakeCWE(t)

			cmd := NewCreateCmd(clientFn)
			cmd.SetIn(strings.NewReader(hostCustomizationCreateSpec(tc.block)))
			if _, err := run(t, cmd, "-f", "-"); err != nil {
				t.Fatalf("create cluster: %v", err)
			}
			if seen := fake.seen(); len(seen) != 1 || seen[0] != "POST /api/clusters" {
				t.Fatalf("requests = %v, want one POST /api/clusters", seen)
			}

			var body map[string]any
			if err := json.Unmarshal(fake.lastRequestBody(), &body); err != nil {
				t.Fatalf("decoding the create body: %v", err)
			}
			config, ok := body["controlPlaneConfig"].(map[string]any)
			if !ok {
				t.Fatalf("controlPlaneConfig missing from the body: %v", body)
			}
			if got := config["hostCustomization"]; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("controlPlaneConfig.hostCustomization = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCreateClusterRejectsUnknownHostCustomizationKeys(t *testing.T) {
	tests := []struct {
		name    string
		block   string
		wantKey string
	}{
		{
			name: "an unsupported step",
			block: `  hostCustomization:
    postBootstrap:
      commands:
        - "true"
`,
			wantKey: "postBootstrap",
		},
		{
			name: "under a file",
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
			fake, clientFn := newFakeCWE(t)

			cmd := NewCreateCmd(clientFn)
			cmd.SetIn(strings.NewReader(hostCustomizationCreateSpec(tc.block)))
			_, err := run(t, cmd, "-f", "-")
			if err == nil {
				t.Fatal("create cluster accepted an unknown hostCustomization key; want error")
			}
			if !strings.Contains(err.Error(), tc.wantKey) {
				t.Errorf("error %q does not name the unknown key %q", err, tc.wantKey)
			}
			if seen := fake.seen(); len(seen) != 0 {
				t.Errorf("requests = %v, want none: the spec must fail before reaching the API", seen)
			}
		})
	}
}

const hostCustomizationBlock = `  hostCustomization:
    preBootstrap:
      files:
        - path: /etc/nvke-e2e/host-customization.conf
          content: "test-stage=written\n"
          owner: root:root
          permissions: "0644"
      commands:
        - "sed -i 's/written/edited/' /etc/nvke-e2e/host-customization.conf"
`

var hostCustomizationWire = map[string]any{
	"preBootstrap": map[string]any{
		"files": []any{map[string]any{
			"path":        "/etc/nvke-e2e/host-customization.conf",
			"content":     "test-stage=written\n",
			"owner":       "root:root",
			"permissions": "0644",
		}},
		"commands": []any{"sed -i 's/written/edited/' /etc/nvke-e2e/host-customization.conf"},
	},
}

func hostCustomizationCreateSpec(block string) string {
	return `
name: my-cluster
controlPlaneKubernetesVersion: "1.30.0"
cniPlugin: calico
etcdEncrypted: false
controlPlaneConfig:
  desiredCount: 3
` + block
}

func createSpec(vip, block string) string {
	spec := "\nname: my-cluster\ncontrolPlaneKubernetesVersion: \"1.30.0\"\ncniPlugin: calico\netcdEncrypted: false\n"
	if vip != "" {
		spec += "controlPlaneVIP: " + vip + "\n"
	}
	spec += "controlPlaneConfig:\n  desiredCount: 3\n"
	if block != "" {
		spec += "  loadBalancer:\n" + block
	}
	return spec
}
