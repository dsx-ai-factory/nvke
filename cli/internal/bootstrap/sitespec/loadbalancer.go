// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sitespec

import (
	"fmt"

	"github.com/spf13/viper"
)

const (
	pathLoadBalancer               = "cluster.loadBalancer"
	pathLoadBalancerExternalHost   = "cluster.loadBalancer.external.host"
	pathLoadBalancerKubeVIPVIP     = "cluster.loadBalancer.kubeVIP.vip"
	pathLoadBalancerFirstMachineIP = "cluster.loadBalancer.firstMachineIP"
)

// LoadBalancer selects how the site cluster's Kubernetes API endpoint is
// provided. Exactly one mode should be set per site. It replaces the deprecated
// Cluster.ControlPlaneVIP field.
type LoadBalancer struct {
	// External is an address that forwards traffic to each control-plane node,
	// which the operator is responsible for managing. NVKE uses the address as the
	// API server endpoint and does not configure kube-vip.
	External *ExternalLoadBalancer `yaml:"external,omitempty"`
	// KubeVIP is a virtual IP that NVKE uses as the API server endpoint and
	// advertises over BGP with a managed kube-vip instance.
	KubeVIP *KubeVIPLoadBalancer `yaml:"kubeVIP,omitempty"`
	// FirstMachineIP uses the first control-plane node's IP as the API server
	// endpoint and does not configure kube-vip. It is for development, and more
	// than one control-plane node requires External or KubeVIP.
	FirstMachineIP *FirstMachineIPLoadBalancer `yaml:"firstMachineIP,omitempty"`
}

type ExternalLoadBalancer struct {
	Host string `yaml:"host"`
}

type KubeVIPLoadBalancer struct {
	VIP string `yaml:"vip"`
}

type FirstMachineIPLoadBalancer struct{}

// normalizeLoadBalancer selects firstMachineIP when the file writes it as an empty
// mapping. It returns an error when loadBalancer has no mode, firstMachineIP has
// no value, or external or kubeVIP has no address.
func normalizeLoadBalancer(v *viper.Viper, c *Cluster) error {
	if lb, ok := v.Get(pathLoadBalancer).(map[string]any); ok {
		if value, present := lb["firstmachineip"]; present && value == nil {
			return fmt.Errorf("%s has no value: write it as an empty mapping, firstMachineIP: {}", pathLoadBalancerFirstMachineIP)
		}
		for _, option := range []struct{ key, path, field string }{
			{"external", pathLoadBalancer + ".external", "host"},
			{"kubevip", pathLoadBalancer + ".kubeVIP", "vip"},
		} {
			value, present := lb[option.key]
			if !present {
				continue
			}
			if fields, _ := value.(map[string]any); fields[option.field] == nil {
				return fmt.Errorf("%s has no %s: set %s.%s", option.path, option.field, option.path, option.field)
			}
		}
	}
	if v.InConfig(pathLoadBalancerFirstMachineIP) {
		if c.LoadBalancer == nil {
			c.LoadBalancer = &LoadBalancer{}
		}
		if c.LoadBalancer.FirstMachineIP == nil {
			c.LoadBalancer.FirstMachineIP = &FirstMachineIPLoadBalancer{}
		}
	}
	if c.LoadBalancer == nil {
		cluster, _ := v.Get("cluster").(map[string]any)
		if _, written := cluster["loadbalancer"]; written {
			return fmt.Errorf("%s has no mode: set exactly one of external, kubeVIP or firstMachineIP", pathLoadBalancer)
		}
	}
	return nil
}

// ControlPlaneEndpoint returns the cluster's API endpoint address, which is the
// address of the external or kubeVIP mode, or the deprecated controlPlaneVIP when
// no loadBalancer is set. It returns an empty string for the firstMachineIP mode
// when neither option is set.
func (c Cluster) ControlPlaneEndpoint() string {
	if lb := c.LoadBalancer; lb != nil {
		switch {
		case lb.External != nil:
			return lb.External.Host
		case lb.KubeVIP != nil:
			return lb.KubeVIP.VIP
		default:
			return ""
		}
	}
	return c.ControlPlaneVIP
}

func (c Cluster) loadBalancerExternalHost() string {
	if c.LoadBalancer == nil || c.LoadBalancer.External == nil {
		return ""
	}
	return c.LoadBalancer.External.Host
}

func (c Cluster) loadBalancerKubeVIP() string {
	if c.LoadBalancer == nil || c.LoadBalancer.KubeVIP == nil {
		return ""
	}
	return c.LoadBalancer.KubeVIP.VIP
}

func (c Cluster) controlPlaneEndpointPath() string {
	if lb := c.LoadBalancer; lb != nil {
		switch {
		case lb.External != nil:
			return pathLoadBalancerExternalHost
		case lb.KubeVIP != nil:
			return pathLoadBalancerKubeVIPVIP
		}
	}
	return pathControlPlaneVIP
}

// checkLoadBalancer reports a cluster.loadBalancer that does not choose exactly
// one mode, one combined with the deprecated cluster.controlPlaneVIP, and an
// empty address.
func (v *validator) checkLoadBalancer(c Cluster) bool {
	lb := c.LoadBalancer
	if lb == nil {
		return true
	}

	optionsSet := 0
	for _, isSet := range []bool{lb.External != nil, lb.KubeVIP != nil, lb.FirstMachineIP != nil} {
		if isSet {
			optionsSet++
		}
	}
	if optionsSet != 1 {
		v.addf("%s must set exactly one of external, kubeVIP or firstMachineIP", pathLoadBalancer)
		return false
	}

	if c.ControlPlaneVIP != "" {
		v.addf("%s is deprecated and cannot be combined with %s: use %s or %s instead",
			pathControlPlaneVIP, pathLoadBalancer, pathLoadBalancerKubeVIPVIP, pathLoadBalancerExternalHost)
		return false
	}

	if (lb.External != nil || lb.KubeVIP != nil) && c.ControlPlaneEndpoint() == "" {
		v.addf("%s must not be empty", c.controlPlaneEndpointPath())
		return false
	}
	return true
}
