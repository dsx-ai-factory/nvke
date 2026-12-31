// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"flag"
	"fmt"
	"net/netip"
	"strings"
)

const (
	DefaultDNSDomain                = "cluster.local"
	DefaultCRISocket                = "unix:///var/run/containerd/containerd.sock"
	DefaultCertificatesDir          = "/etc/kubernetes/pki"
	DefaultKubeletDropInDir         = "/etc/kubernetes/kubelet.conf.d"
	DefaultKubeletKubeconfigPath    = "/etc/kubernetes/kubelet.conf"
	DefaultKubeletConfigPath        = "/var/lib/kubelet/config.yaml"
	DefaultKubeletSystemdDropInPath = "/etc/systemd/system/kubelet.service.d/20-nvke-bootstrap.conf"
	DefaultBootstrapScriptPath      = "/run/nvke/bootstrap-worker.sh"
	DefaultJoinCommand              = "/bin/bash " + DefaultBootstrapScriptPath
)

// Config holds provider-level defaults for CABPNVKE.
type Config struct {
	DefaultDNSDomain   string
	ClusterDNSOverride []string
	DefaultCRISocket   string

	clusterDNSFlag string
}

// Default returns a Config populated with built-in defaults.
func Default() Config {
	return Config{
		DefaultDNSDomain: DefaultDNSDomain,
		DefaultCRISocket: DefaultCRISocket,
	}
}

// BindFlags registers CLI flags for provider configuration.
func (c *Config) BindFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.DefaultDNSDomain, "default-dns-domain", c.DefaultDNSDomain, "Default Kubernetes cluster DNS domain.")
	fs.StringVar(&c.clusterDNSFlag, "cluster-dns", "", "Optional comma-separated cluster DNS resolver IPs overriding service CIDR derivation.")
	fs.StringVar(&c.DefaultCRISocket, "default-cri-socket", c.DefaultCRISocket, "Default container runtime socket path.")
}

// Finalize normalizes and validates flag values after flag.Parse.
func (c *Config) Finalize() error {
	if c.clusterDNSFlag == "" {
		return nil
	}
	var ips []string
	for raw := range strings.SplitSeq(c.clusterDNSFlag, ",") {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		addr, err := netip.ParseAddr(trimmed)
		if err != nil {
			return fmt.Errorf("invalid --cluster-dns IP %q: %w", trimmed, err)
		}
		if addr.Zone() != "" {
			return fmt.Errorf("invalid --cluster-dns IP %q: zone identifier is not allowed", trimmed)
		}
		ips = append(ips, addr.String())
	}
	if len(ips) == 0 {
		return fmt.Errorf("invalid --cluster-dns %q: must contain at least one IP address", c.clusterDNSFlag)
	}
	c.ClusterDNSOverride = ips
	return nil
}
