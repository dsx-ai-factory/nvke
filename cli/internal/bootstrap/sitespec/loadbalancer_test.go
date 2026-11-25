// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sitespec

import (
	"fmt"
	"strings"
	"testing"
)

func TestLoad_LoadBalancer(t *testing.T) {
	tests := []struct {
		name  string
		nodes int
		block string
		check func(t *testing.T, lb *LoadBalancer)
	}{
		{
			name:  "external",
			nodes: 3,
			block: "  loadBalancer:\n    external:\n      host: \"10.0.0.100\"\n",
			check: func(t *testing.T, lb *LoadBalancer) {
				if lb.External == nil || lb.External.Host != "10.0.0.100" {
					t.Errorf("External = %+v, want host 10.0.0.100", lb.External)
				}
				if lb.KubeVIP != nil || lb.FirstMachineIP != nil {
					t.Errorf("only external should be set, got %+v", lb)
				}
			},
		},
		{
			name:  "kubeVIP",
			nodes: 3,
			block: "  loadBalancer:\n    kubeVIP:\n      vip: \"10.0.0.101\"\n",
			check: func(t *testing.T, lb *LoadBalancer) {
				if lb.KubeVIP == nil || lb.KubeVIP.VIP != "10.0.0.101" {
					t.Errorf("KubeVIP = %+v, want vip 10.0.0.101", lb.KubeVIP)
				}
				if lb.External != nil || lb.FirstMachineIP != nil {
					t.Errorf("only kubeVIP should be set, got %+v", lb)
				}
			},
		},
		{
			name:  "firstMachineIP",
			nodes: 1,
			block: "  loadBalancer:\n    firstMachineIP: {}\n",
			check: func(t *testing.T, lb *LoadBalancer) {
				if lb.FirstMachineIP == nil {
					t.Error("FirstMachineIP is nil; an empty mapping must still select the option")
				}
				if lb.External != nil || lb.KubeVIP != nil {
					t.Errorf("only firstMachineIP should be set, got %+v", lb)
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inv, err := Load(writeTemp(t, loadBalancerSpecYAML(tc.nodes, tc.block)))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if inv.Cluster.LoadBalancer == nil {
				t.Fatal("Cluster.LoadBalancer is nil after loading a spec that sets it")
			}
			if inv.Cluster.ControlPlaneVIP != "" {
				t.Errorf("ControlPlaneVIP = %q, want empty: nothing set the deprecated field", inv.Cluster.ControlPlaneVIP)
			}
			tc.check(t, inv.Cluster.LoadBalancer)
		})
	}
}

func TestLoad_LoadBalancerAbsentWhenNotSet(t *testing.T) {
	inv, err := Load(writeTemp(t, validYAML))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if inv.Cluster.LoadBalancer != nil {
		t.Errorf("LoadBalancer = %+v, want nil for a spec that only sets controlPlaneVIP", inv.Cluster.LoadBalancer)
	}
	if inv.Cluster.ControlPlaneVIP != "10.0.0.100" {
		t.Errorf("ControlPlaneVIP = %q, want the legacy value kept", inv.Cluster.ControlPlaneVIP)
	}
}

func TestLoad_LoadBalancerRejected(t *testing.T) {
	tests := []struct {
		name  string
		env   map[string]string
		block string
		want  []string
	}{
		// An unknown key is named
		{
			name:  "unknown option",
			block: "  loadBalancer:\n    typo: x\n",
			want:  []string{"typo"},
		},
		{
			name:  "unknown key under external",
			block: "  loadBalancer:\n    external:\n      host: \"10.0.0.100\"\n      port: 6443\n",
			want:  []string{"port"},
		},
		{
			name:  "unknown key under kubeVIP",
			block: "  loadBalancer:\n    kubeVIP:\n      vip: \"10.0.0.100\"\n      vipp: \"10.0.0.101\"\n",
			want:  []string{"vipp"},
		},
		{
			name:  "unknown key under firstMachineIP",
			block: "  loadBalancer:\n    firstMachineIP:\n      typo: x\n",
			want:  []string{"typo"},
		},

		// A loadBalancer written with no mode is refused
		{
			name:  "empty mapping",
			block: "  loadBalancer: {}\n",
			want:  []string{pathLoadBalancer, "exactly one"},
		},
		{
			name:  "blank",
			block: "  loadBalancer:\n",
			want:  []string{pathLoadBalancer, "exactly one"},
		},
		{
			name:  "null",
			block: "  loadBalancer: ~\n",
			want:  []string{pathLoadBalancer, "exactly one"},
		},

		// An external or kubeVIP written without its address
		{
			name:  "kubeVIP empty mapping",
			block: "  loadBalancer:\n    kubeVIP: {}\n",
			want:  []string{pathLoadBalancer + ".kubeVIP has no vip", pathLoadBalancerKubeVIPVIP},
		},
		{
			name:  "kubeVIP blank",
			block: "  loadBalancer:\n    kubeVIP:\n",
			want:  []string{pathLoadBalancer + ".kubeVIP has no vip", pathLoadBalancerKubeVIPVIP},
		},
		{
			name:  "kubeVIP with a blank vip",
			block: "  loadBalancer:\n    kubeVIP:\n      vip:\n",
			want:  []string{pathLoadBalancer + ".kubeVIP has no vip", pathLoadBalancerKubeVIPVIP},
		},
		{
			name:  "external empty mapping",
			block: "  loadBalancer:\n    external: {}\n",
			want:  []string{pathLoadBalancer + ".external has no host", pathLoadBalancerExternalHost},
		},
		{
			name:  "external null",
			block: "  loadBalancer:\n    external: ~\n",
			want:  []string{pathLoadBalancer + ".external has no host", pathLoadBalancerExternalHost},
		},
		{
			name:  "external with a blank host",
			block: "  loadBalancer:\n    external:\n      host:\n",
			want:  []string{pathLoadBalancer + ".external has no host", pathLoadBalancerExternalHost},
		},

		// firstMachineIP should have no fields
		{
			name:  "firstMachineIP blank",
			block: "  loadBalancer:\n    firstMachineIP:\n",
			want:  []string{pathLoadBalancerFirstMachineIP, "has no value", "firstMachineIP: {}"},
		},
		{
			name:  "firstMachineIP null",
			block: "  loadBalancer:\n    firstMachineIP: ~\n",
			want:  []string{pathLoadBalancerFirstMachineIP, "has no value", "firstMachineIP: {}"},
		},

		// More than one mode is refused
		{
			name:  "firstMachineIP with kubeVIP",
			block: "  loadBalancer:\n    firstMachineIP: {}\n    kubeVIP:\n      vip: \"10.0.0.100\"\n",
			want:  []string{pathLoadBalancer, "exactly one"},
		},
		{
			name:  "firstMachineIP with external",
			block: "  loadBalancer:\n    firstMachineIP: {}\n    external:\n      host: \"10.0.0.100\"\n",
			want:  []string{pathLoadBalancer, "exactly one"},
		},

		// CLUSTER_CONTROL_PLANE_VIP conflicts with a loadBalancer written in the file
		{
			name:  "CLUSTER_CONTROL_PLANE_VIP with a loadBalancer in the file",
			env:   map[string]string{"CLUSTER_CONTROL_PLANE_VIP": "10.0.0.100"},
			block: "  loadBalancer:\n    kubeVIP:\n      vip: \"10.0.0.100\"\n",
			want:  []string{pathControlPlaneVIP, pathLoadBalancer, "deprecated"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			_, err := Load(writeTemp(t, loadBalancerSpecYAML(1, tc.block)))
			if err == nil {
				t.Fatalf("Load accepted the loadBalancer; want an error containing %q", tc.want)
			}
			assertErrContains(t, err, tc.want...)
		})
	}
}

func TestLoad_FirstMachineIPWithDevelopmentOverride(t *testing.T) {
	const firstMachineIP = "  loadBalancer:\n    firstMachineIP: {}\n"
	tests := []struct {
		name string
		nico bool
		spec string
	}{
		{
			name: "provisioned",
			spec: loadBalancerSpecYAML(3, firstMachineIP),
		},
		{
			name: "nico",
			nico: true,
			spec: strings.Replace(nicoYAML, "  controlPlaneVIP: \"10.0.0.100\"\n", firstMachineIP, 1),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := writeTemp(t, tc.spec)
			if tc.nico {
				path = writeNicoTemp(t, tc.spec)
			}

			inv, err := Load(path, WithAllowControlPlaneWithoutVIP(true))
			if err != nil {
				t.Fatalf("Load with the development override: %v", err)
			}
			if inv.Cluster.LoadBalancer == nil || inv.Cluster.LoadBalancer.FirstMachineIP == nil {
				t.Fatalf("LoadBalancer = %+v, want firstMachineIP selected", inv.Cluster.LoadBalancer)
			}
			if inv.ControlPlaneCount() != 3 {
				t.Errorf("ControlPlaneCount() = %d, want 3", inv.ControlPlaneCount())
			}
			if endpoint := inv.Cluster.ControlPlaneEndpoint(); endpoint != "" {
				t.Errorf("ControlPlaneEndpoint() = %q, want empty for firstMachineIP", endpoint)
			}

			if _, err := Load(path); err == nil {
				t.Fatal("an override load changed later default validation")
			}
		})
	}
}

type validateCase struct {
	name         string
	legacyVIP    string
	lb           *LoadBalancer
	nodes        int
	wantErr      []string
	wantNotInErr []string
}

func TestValidate_LoadBalancer(t *testing.T) {
	tests := []validateCase{
		// Valid shapes
		{
			name: "external",
			lb:   externalLB("10.0.0.100"),
		},
		{
			name: "external public address",
			lb:   externalLB("198.51.100.10"),
		},
		{
			name: "kubeVIP",
			lb:   kubeVIPLB("10.0.0.100"),
		},
		{
			name: "kubeVIP equal to a node IP",
			lb:   kubeVIPLB("10.0.0.1"),
		},
		{
			name:  "firstMachineIP with one node",
			lb:    firstMachineIPLB(),
			nodes: 1,
		},

		// Invalid with multiple options set
		{
			name:    "nothing selected",
			lb:      &LoadBalancer{},
			wantErr: []string{pathLoadBalancer, "exactly one"},
		},
		{
			name:    "external and kubeVIP",
			lb:      &LoadBalancer{External: &ExternalLoadBalancer{Host: "10.0.0.100"}, KubeVIP: &KubeVIPLoadBalancer{VIP: "10.0.0.101"}},
			wantErr: []string{pathLoadBalancer, "exactly one"},
		},
		{
			name:    "external and firstMachineIP",
			lb:      &LoadBalancer{External: &ExternalLoadBalancer{Host: "10.0.0.100"}, FirstMachineIP: &FirstMachineIPLoadBalancer{}},
			wantErr: []string{pathLoadBalancer, "exactly one"},
		},
		{
			name: "all three",
			lb: &LoadBalancer{
				External:       &ExternalLoadBalancer{Host: "10.0.0.100"},
				KubeVIP:        &KubeVIPLoadBalancer{VIP: "10.0.0.101"},
				FirstMachineIP: &FirstMachineIPLoadBalancer{},
			},
			wantErr: []string{pathLoadBalancer, "exactly one"},
		},

		// controlPlaneVIP cannot be combined with loadBalancer option
		{
			name:      "kubeVIP with the deprecated controlPlaneVIP",
			legacyVIP: "10.0.0.100",
			lb:        kubeVIPLB("10.0.0.100"),
			wantErr:   []string{pathControlPlaneVIP, pathLoadBalancer, "deprecated"},
		},
		{
			name:      "external with the deprecated controlPlaneVIP",
			legacyVIP: "10.0.0.100",
			lb:        externalLB("10.0.0.101"),
			wantErr:   []string{pathControlPlaneVIP, pathLoadBalancer, "deprecated"},
		},
		{
			name:      "firstMachineIP with the deprecated controlPlaneVIP",
			legacyVIP: "10.0.0.100",
			lb:        firstMachineIPLB(),
			nodes:     1,
			wantErr:   []string{pathControlPlaneVIP, pathLoadBalancer, "deprecated"},
		},

		// Empty addresses for external and kubeVIP are rejected
		{
			name:    "empty external host",
			lb:      externalLB(""),
			wantErr: []string{pathLoadBalancerExternalHost + " must not be empty"},
		},
		{
			name:    "empty kubeVIP vip",
			lb:      kubeVIPLB(""),
			wantErr: []string{pathLoadBalancerKubeVIPVIP + " must not be empty"},
		},

		// With no endpoint set the first node's IP is the endpoint
		{
			name:    "nothing set with several nodes",
			wantErr: []string{pathLoadBalancerKubeVIPVIP, pathLoadBalancerExternalHost, pathControlPlaneVIP, "is required"},
		},
		{
			name: "firstMachineIP with several nodes",
			lb:   firstMachineIPLB(),
			wantErr: []string{
				pathLoadBalancerFirstMachineIP, "is not allowed with more than one control-plane node",
				pathLoadBalancerKubeVIPVIP, pathLoadBalancerExternalHost,
			},
		},
	}

	runValidateCases(t, tests)
}

func TestValidate_LoadBalancerAddress(t *testing.T) {
	badAddresses := []struct {
		name    string
		address string
		want    []string
	}{
		{"not an IP address", "not-an-ip", []string{"is not a valid IP address"}},
		{"address with leading whitespace", " 10.0.0.100", []string{"is not a valid IP address"}},
		{"IPv6 address", "2001:db8::1", []string{"must be an IPv4 address"}},
		{"IPv4-mapped IPv6 address", "::ffff:10.0.0.100", []string{"must be an IPv4 address"}},
		{"loopback address", "127.0.0.1", []string{"routable unicast"}},
		{"unspecified address", "0.0.0.0", []string{"routable unicast"}},
		{"multicast address", "224.0.0.1", []string{"routable unicast"}},
		{"link-local address", "169.254.0.1", []string{"routable unicast"}},
		{"broadcast address", "255.255.255.255", []string{"routable unicast"}},
		{"inside the pod CIDR", "10.100.0.10", []string{"is inside", pathPodCidr}},
		{"inside the service CIDR", "10.200.0.10", []string{"is inside", pathServiceCidr}},
	}
	var tests []validateCase
	for _, holder := range []struct {
		name  string
		path  string
		other string
		lb    func(address string) *LoadBalancer
	}{
		{name: "external", path: pathLoadBalancerExternalHost, other: pathLoadBalancerKubeVIPVIP, lb: externalLB},
		{name: "kubeVIP", path: pathLoadBalancerKubeVIPVIP, other: pathLoadBalancerExternalHost, lb: kubeVIPLB},
	} {
		for _, bad := range badAddresses {
			tests = append(tests, validateCase{
				name:         holder.name + " " + bad.name,
				lb:           holder.lb(bad.address),
				wantErr:      append([]string{holder.path}, bad.want...),
				wantNotInErr: []string{holder.other, pathControlPlaneVIP},
			})
		}
	}

	// A spec that only sets the deprecated field still gets errors naming
	// cluster.controlPlaneVIP.
	for _, bad := range badAddresses {
		tests = append(tests, validateCase{
			name:         "deprecated controlPlaneVIP " + bad.name,
			legacyVIP:    bad.address,
			wantErr:      append([]string{pathControlPlaneVIP}, bad.want...),
			wantNotInErr: []string{pathLoadBalancer},
		})
	}

	runValidateCases(t, tests)
}

func runValidateCases(t *testing.T, tests []validateCase) {
	t.Helper()
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inv := minimalValid()
			inv.Cluster.ControlPlaneVIP = tc.legacyVIP
			inv.Cluster.LoadBalancer = tc.lb
			if tc.nodes > 0 {
				inv.Cluster.Nodes = inv.Cluster.Nodes[:tc.nodes]
			}
			err := inv.Validate()
			if len(tc.wantErr) == 0 {
				if err != nil {
					t.Fatalf("Validate rejected a valid loadBalancer: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate accepted an invalid loadBalancer; want an error containing %q", tc.wantErr)
			}
			assertErrContains(t, err, tc.wantErr...)
			assertErrNotContains(t, err, tc.wantNotInErr...)
		})
	}
}

func TestValidate_LoadBalancerNico(t *testing.T) {
	tests := []struct {
		name    string
		lb      *LoadBalancer
		count   int
		wantErr string
	}{
		{name: "kubeVIP with three nodes", lb: kubeVIPLB("10.0.0.100"), count: 3},
		{name: "external with three nodes", lb: externalLB("10.0.0.100"), count: 3},
		{name: "firstMachineIP with one node", lb: firstMachineIPLB(), count: 1},
		{name: "firstMachineIP with three nodes", lb: firstMachineIPLB(), count: 3, wantErr: "is not allowed with more than one control-plane node"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			inv := minimalValid()
			makeNico(inv)
			inv.Infra.Nico.ControlPlane.Count = tc.count
			inv.Cluster.ControlPlaneVIP = ""
			inv.Cluster.LoadBalancer = tc.lb
			err := inv.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("Validate accepted the spec; want an error containing %q", tc.wantErr)
			}
			assertErrContains(t, err, tc.wantErr)
		})
	}
}

func TestCluster_ControlPlaneEndpoint(t *testing.T) {
	tests := []struct {
		name     string
		cluster  Cluster
		wantAddr string
		wantPath string
	}{
		{
			name:     "nothing set",
			cluster:  Cluster{},
			wantPath: pathControlPlaneVIP,
		},
		{
			name:     "deprecated controlPlaneVIP",
			cluster:  Cluster{ControlPlaneVIP: "10.0.0.100"},
			wantAddr: "10.0.0.100",
			wantPath: pathControlPlaneVIP,
		},
		{
			name:     "external",
			cluster:  Cluster{LoadBalancer: externalLB("10.0.0.101")},
			wantAddr: "10.0.0.101",
			wantPath: pathLoadBalancerExternalHost,
		},
		{
			name:     "kubeVIP",
			cluster:  Cluster{LoadBalancer: kubeVIPLB("10.0.0.102")},
			wantAddr: "10.0.0.102",
			wantPath: pathLoadBalancerKubeVIPVIP,
		},
		{
			name:     "firstMachineIP has no address",
			cluster:  Cluster{LoadBalancer: firstMachineIPLB()},
			wantPath: pathControlPlaneVIP,
		},
		{
			name:     "empty loadBalancer has no address",
			cluster:  Cluster{LoadBalancer: &LoadBalancer{}},
			wantPath: pathControlPlaneVIP,
		},
		{
			name:     "loadBalancer wins over a stale deprecated value",
			cluster:  Cluster{ControlPlaneVIP: "10.0.0.100", LoadBalancer: kubeVIPLB("10.0.0.102")},
			wantAddr: "10.0.0.102",
			wantPath: pathLoadBalancerKubeVIPVIP,
		},
		{
			name:     "firstMachineIP ignores a stale deprecated value",
			cluster:  Cluster{ControlPlaneVIP: "10.0.0.100", LoadBalancer: firstMachineIPLB()},
			wantPath: pathControlPlaneVIP,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cluster.ControlPlaneEndpoint(); got != tc.wantAddr {
				t.Errorf("ControlPlaneEndpoint() = %q, want %q", got, tc.wantAddr)
			}
			if got := tc.cluster.controlPlaneEndpointPath(); got != tc.wantPath {
				t.Errorf("controlPlaneEndpointPath() = %q, want %q", got, tc.wantPath)
			}
		})
	}
}

func loadBalancerSpecYAML(nodeCount int, block string) string {
	var b strings.Builder
	b.WriteString("clusterName: nvke-site\ncluster:\n  nodes:\n")
	for i := 1; i <= nodeCount; i++ {
		fmt.Fprintf(&b, "    - name: node%d\n      ip: 10.0.0.%d\n", i, i)
	}
	b.WriteString("  k8sVersion: \"1.32.0\"\n")
	b.WriteString("  cniName: ovn-kubernetes\n")
	b.WriteString("  podCidr: \"10.100.0.0/16\"\n")
	b.WriteString("  serviceCidr: \"10.200.0.0/16\"\n")
	b.WriteString(block)
	return b.String()
}

func externalLB(host string) *LoadBalancer {
	return &LoadBalancer{External: &ExternalLoadBalancer{Host: host}}
}

func kubeVIPLB(vip string) *LoadBalancer {
	return &LoadBalancer{KubeVIP: &KubeVIPLoadBalancer{VIP: vip}}
}

func firstMachineIPLB() *LoadBalancer {
	return &LoadBalancer{FirstMachineIP: &FirstMachineIPLoadBalancer{}}
}

func assertErrContains(t *testing.T, err error, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func assertErrNotContains(t *testing.T, err error, unwanted ...string) {
	t.Helper()
	for _, text := range unwanted {
		if strings.Contains(err.Error(), text) {
			t.Errorf("error %q contains %q, which the spec did not set", err, text)
		}
	}
}
