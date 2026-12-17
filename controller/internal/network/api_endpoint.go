// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package network

import (
	"fmt"
	"net/netip"
	"strings"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// ValidateAPIEndpoint checks that the endpoint is a routable IPv4 unicast address
// and doesnt't overlap with the service and pod CIDRs.
func ValidateAPIEndpoint(endpoint string, podCIDRs []netip.Prefix, serviceCIDR netip.Prefix) error {
	addr, err := netip.ParseAddr(endpoint)
	if err != nil {
		return fmt.Errorf("invalid control-plane endpoint %q: %w", endpoint, err)
	}
	if !addr.Is4() {
		return fmt.Errorf("invalid control-plane endpoint %q: must be an IPv4 address", endpoint)
	}

	if !addr.IsGlobalUnicast() {
		return fmt.Errorf("invalid control-plane endpoint %q: must be a routable unicast address", endpoint)
	}
	for _, podCIDR := range podCIDRs {
		if podCIDR.Contains(addr) {
			return fmt.Errorf("control-plane endpoint %q overlaps network.podCIDR %q", endpoint, podCIDR)
		}
	}
	if serviceCIDR.Contains(addr) {
		return fmt.Errorf("control-plane endpoint %q overlaps network.serviceCIDR %q", endpoint, serviceCIDR)
	}
	return nil
}

// ValidateAPIEndpointForCluster checks that the endpoint is a routable IPv4 unicast address
// and doesnt't overlap with the cluster's service and pod CIDRs.
func ValidateAPIEndpointForCluster(cluster db.Cluster, endpoint string) error {
	var podCIDRs []netip.Prefix
	for part := range strings.SplitSeq(cluster.PodCIDR, ",") {
		podCIDR, err := netip.ParsePrefix(strings.TrimSpace(part))
		if err != nil {
			return fmt.Errorf("parsing the cluster's pod CIDR %q: %w", cluster.PodCIDR, err)
		}
		podCIDRs = append(podCIDRs, podCIDR.Masked())
	}
	serviceCIDR, err := netip.ParsePrefix(cluster.ServiceCIDR)
	if err != nil {
		return fmt.Errorf("parsing the cluster's service CIDR %q: %w", cluster.ServiceCIDR, err)
	}
	return ValidateAPIEndpoint(endpoint, podCIDRs, serviceCIDR.Masked())
}
