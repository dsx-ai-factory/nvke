// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

/*
Returns how a create request configures the Kubernetes API endpoint. At most one load balancer mode must be set.
If no mode is provided, it is returned as firstMachineIP and the cluster will use the first control-plane node's IP as
the cluster endpoint.

A request which sets only the deprecated controlPlaneVIP is returned as loadBalancer.kubeVIP with that address. When
controlPlaneVIP is sent together with loadBalancer, it must equal the kubeVIP or external mode address and it cannot
be combined with firstMachineIP.
*/
func resolveLoadBalancerFromCreateRequest(req *api.CreateClusterRequest) (*api.LoadBalancer, error) {
	deprecatedVIP := strings.TrimSpace(req.ControlPlaneVIP)
	var requested *api.LoadBalancer
	if req.ControlPlaneConfig != nil {
		requested = req.ControlPlaneConfig.LoadBalancer
	}
	if requested == nil {
		if deprecatedVIP == "" {
			return &api.LoadBalancer{FirstMachineIP: &api.FirstMachineIPLoadBalancer{}}, nil
		}
		return &api.LoadBalancer{KubeVIP: &api.KubeVIPLoadBalancer{Vip: deprecatedVIP}}, nil
	}

	optionsSet := 0
	for _, isSet := range []bool{requested.External != nil, requested.KubeVIP != nil, requested.FirstMachineIP != nil, requested.Infrastructure != nil} {
		if isSet {
			optionsSet++
		}
	}
	if optionsSet != 1 {
		return nil, errors.New("controlPlaneConfig.loadBalancer must set exactly one of external, kubeVIP, firstMachineIP or infrastructure")
	}

	out := &api.LoadBalancer{}
	endpointAddress := ""
	switch {
	case requested.External != nil:
		host, err := trimRequiredAddress("controlPlaneConfig.loadBalancer.external.host", requested.External.Host)
		if err != nil {
			return nil, err
		}
		out.External = &api.ExternalLoadBalancer{Host: host}
		endpointAddress = host
	case requested.KubeVIP != nil:
		vip, err := trimRequiredAddress("controlPlaneConfig.loadBalancer.kubeVIP.vip", requested.KubeVIP.Vip)
		if err != nil {
			return nil, err
		}
		out.KubeVIP = &api.KubeVIPLoadBalancer{Vip: vip}
		endpointAddress = vip
	case requested.Infrastructure != nil:
		if req.Infra == nil {
			return nil, errors.New("controlPlaneConfig.loadBalancer.infrastructure requires infra")
		}
		out.Infrastructure = &api.InfrastructureLoadBalancer{}
	default:
		out.FirstMachineIP = &api.FirstMachineIPLoadBalancer{}
	}

	if deprecatedVIP != "" {
		if out.FirstMachineIP != nil {
			return nil, errors.New("controlPlaneVIP cannot be combined with controlPlaneConfig.loadBalancer.firstMachineIP")
		}
		if out.Infrastructure != nil {
			return nil, errors.New("controlPlaneVIP cannot be combined with controlPlaneConfig.loadBalancer.infrastructure")
		}
		if deprecatedVIP != endpointAddress {
			return nil, fmt.Errorf(
				"controlPlaneVIP %q must equal the address in controlPlaneConfig.loadBalancer (%q), or be omitted: "+
					"controlPlaneVIP is deprecated, use controlPlaneConfig.loadBalancer instead",
				deprecatedVIP, endpointAddress,
			)
		}
	}
	return out, nil
}

func getAPIEndpointFromCreateRequest(req *api.CreateClusterRequest) (string, error) {
	loadBalancer, err := resolveLoadBalancerFromCreateRequest(req)
	if err != nil {
		return "", err
	}
	return dbLoadBalancerFromAPI(loadBalancer).Endpoint(), nil
}

func trimRequiredAddress(field, value string) (string, error) {
	address := strings.TrimSpace(value)
	if address == "" {
		return "", fmt.Errorf("%s must not be empty", field)
	}
	return address, nil
}

func dbLoadBalancerFromAPI(lb *api.LoadBalancer) *db.LoadBalancer {
	if lb == nil {
		return nil
	}
	out := &db.LoadBalancer{}
	if lb.External != nil {
		out.External = &db.ExternalLoadBalancer{Host: strings.TrimSpace(lb.External.Host)}
	}
	if lb.KubeVIP != nil {
		out.KubeVIP = &db.KubeVIPLoadBalancer{VIP: strings.TrimSpace(lb.KubeVIP.Vip)}
	}
	if lb.FirstMachineIP != nil {
		out.FirstMachineIP = &db.FirstMachineIPLoadBalancer{}
	}
	if lb.Infrastructure != nil {
		out.Infrastructure = &db.InfrastructureLoadBalancer{}
	}
	return out
}

func apiLoadBalancerFromDB(lb *db.LoadBalancer) *api.LoadBalancer {
	if lb == nil {
		return nil
	}
	out := &api.LoadBalancer{}
	if lb.External != nil {
		out.External = &api.ExternalLoadBalancer{Host: lb.External.Host}
	}
	if lb.KubeVIP != nil {
		out.KubeVIP = &api.KubeVIPLoadBalancer{Vip: lb.KubeVIP.VIP}
	}
	if lb.FirstMachineIP != nil {
		out.FirstMachineIP = &api.FirstMachineIPLoadBalancer{}
	}
	if lb.Infrastructure != nil {
		out.Infrastructure = &api.InfrastructureLoadBalancer{}
	}
	return out
}
