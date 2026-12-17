// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package join

import (
	"fmt"
	"net/netip"
)

// DeriveClusterDNS computes the conventional Kubernetes cluster DNS server IPs
// (the 10th address in each service CIDR, e.g. 10.96.0.10 for 10.96.0.0/12).
// This matches the standard kube-dns ClusterIP convention used by kubeadm and
// most control-plane providers, though Kubernetes does not enforce it. Clusters
// using a different DNS IP can override this via the controller --cluster-dns
// flag or a kubelet drop-in under /etc/kubernetes/kubelet.conf.d/.
func DeriveClusterDNS(serviceCIDRs []string) ([]string, error) {
	if len(serviceCIDRs) == 0 {
		return nil, fmt.Errorf("cluster service CIDR is required to derive clusterDNS")
	}

	dnsIPs := make([]string, 0, len(serviceCIDRs))
	for _, cidr := range serviceCIDRs {
		ip, err := tenthIPFromCIDR(cidr)
		if err != nil {
			return nil, fmt.Errorf("deriving cluster DNS IP from service CIDR %q: %w", cidr, err)
		}
		dnsIPs = append(dnsIPs, ip.String())
	}
	return dnsIPs, nil
}

func tenthIPFromCIDR(cidr string) (netip.Addr, error) {
	prefix, err := netip.ParsePrefix(cidr)
	if err != nil {
		return netip.Addr{}, err
	}
	masked := prefix.Masked()
	addr := masked.Addr()
	for range 10 {
		addr = addr.Next()
	}
	if !masked.Contains(addr) {
		return netip.Addr{}, fmt.Errorf("CIDR %q does not contain its 10th address", cidr)
	}
	return addr, nil
}
