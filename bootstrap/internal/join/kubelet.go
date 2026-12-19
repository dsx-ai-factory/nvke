// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package join

import (
	_ "embed"
	"fmt"
	"path"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/yaml"

	bootstrapv1 "github.com/dsx-ai-factory/nvke/bootstrap/api/v1alpha1"
)

const (
	kubeletAPIVersion = "kubelet.config.k8s.io/v1beta1"

	maxParallelImagePulls = int32(4)
	podPidsLimit          = int64(16384)
	hostnameOverrideFlag  = "hostname-override"
)

type kubeletX509Authentication struct {
	ClientCAFile string `json:"clientCAFile,omitempty"`
}

type kubeletWebhookAuthentication struct {
	Enabled *bool `json:"enabled,omitempty"`
}

type kubeletAnonymousAuthentication struct {
	Enabled *bool `json:"enabled,omitempty"`
}

type kubeletAuthentication struct {
	X509      kubeletX509Authentication      `json:"x509,omitempty"`
	Webhook   kubeletWebhookAuthentication   `json:"webhook,omitempty"`
	Anonymous kubeletAnonymousAuthentication `json:"anonymous,omitempty"`
}

type kubeletAuthorization struct {
	Mode string `json:"mode,omitempty"`
}

// kubeletConfiguration is the subset of kubelet.config.k8s.io/v1beta1
// KubeletConfiguration rendered by CABPNVKE. Defining the fields locally avoids
// marshaling upstream KubeletConfiguration's non-omitted zero-valued fields
// (which would override kubelet defaults) and avoids maintaining a full forked
// copy of k8s.io/kubelet/config/v1beta1.
type kubeletConfiguration struct {
	metav1.TypeMeta `json:",inline"`

	Authentication           kubeletAuthentication `json:"authentication,omitempty"`
	Authorization            kubeletAuthorization  `json:"authorization,omitempty"`
	CgroupDriver             string                `json:"cgroupDriver,omitempty"`
	ClusterDNS               []string              `json:"clusterDNS,omitempty"`
	ClusterDomain            string                `json:"clusterDomain,omitempty"`
	ContainerRuntimeEndpoint string                `json:"containerRuntimeEndpoint,omitempty"`
	RegisterWithTaints       []corev1.Taint        `json:"registerWithTaints,omitempty"`
	RotateCertificates       bool                  `json:"rotateCertificates,omitempty"`
	ServerTLSBootstrap       bool                  `json:"serverTLSBootstrap,omitempty"`
	SerializeImagePulls      *bool                 `json:"serializeImagePulls,omitempty"`
	MaxParallelImagePulls    *int32                `json:"maxParallelImagePulls,omitempty"`
	TLSCipherSuites          []string              `json:"tlsCipherSuites,omitempty"`
	PodPidsLimit             *int64                `json:"podPidsLimit,omitempty"`
	SeccompDefault           *bool                 `json:"seccompDefault,omitempty"`
}

// KubeletConfigInput holds inputs for rendering NVKE's baseline KubeletConfiguration.
type KubeletConfigInput struct {
	CertificatesDir string
	ClusterDomain   string
	ClusterDNS      []string
	CRISocket       string
}

// RenderKubeletConfiguration marshals NVKE's worker baseline KubeletConfiguration.
func RenderKubeletConfiguration(in KubeletConfigInput) ([]byte, error) {
	if len(in.ClusterDNS) == 0 {
		return nil, fmt.Errorf("clusterDNS must not be empty")
	}
	if in.ClusterDomain == "" {
		return nil, fmt.Errorf("clusterDomain must not be empty")
	}
	if in.CertificatesDir == "" {
		return nil, fmt.Errorf("certificatesDir must not be empty")
	}
	if in.CRISocket == "" {
		return nil, fmt.Errorf("criSocket must not be empty")
	}

	cfg := kubeletConfiguration{
		APIVersion: kubeletAPIVersion,
		Kind:       "KubeletConfiguration",
		Authentication: kubeletAuthentication{
			Anonymous: kubeletAnonymousAuthentication{Enabled: new(false)},
			Webhook:   kubeletWebhookAuthentication{Enabled: new(true)},
			X509: kubeletX509Authentication{
				ClientCAFile: path.Join(in.CertificatesDir, "ca.crt"),
			},
		},
		Authorization: kubeletAuthorization{
			Mode: "Webhook",
		},
		CgroupDriver:             "systemd",
		ClusterDNS:               in.ClusterDNS,
		ClusterDomain:            in.ClusterDomain,
		ContainerRuntimeEndpoint: in.CRISocket,
		RegisterWithTaints:       []corev1.Taint{clusterv1.NodeUninitializedTaint},
		RotateCertificates:       true,
		ServerTLSBootstrap:       true,
		SerializeImagePulls:      new(false),
		MaxParallelImagePulls:    new(maxParallelImagePulls),
		TLSCipherSuites: []string{
			"TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384",
			"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
			"TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
			"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
			"TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305",
			"TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305",
		},
		PodPidsLimit:   new(podPidsLimit),
		SeccompDefault: new(true),
	}

	return yaml.Marshal(cfg)
}

// KubeletDropInInput holds inputs for rendering the kubelet systemd drop-in
// (/etc/systemd/system/kubelet.service.d/20-nvke-bootstrap.conf).
type KubeletDropInInput struct {
	BootstrapKubeconfigPath string
	KubeletKubeconfigPath   string
	KubeletConfigPath       string
	KubeletDropInDir        string
	NodeName                string
	KubeletExtraArgs        []bootstrapv1.Arg
}

// RenderKubeletSystemdDropIn formats a self-contained systemd drop-in for
// kubelet.service so worker bootstrap does not depend on 10-kubeadm.conf.
func RenderKubeletSystemdDropIn(in KubeletDropInInput) string {
	var kubeconfigArgs []string
	if in.BootstrapKubeconfigPath != "" {
		kubeconfigArgs = append(kubeconfigArgs, formatKubeletFlag("bootstrap-kubeconfig", in.BootstrapKubeconfigPath))
	}
	if in.KubeletKubeconfigPath != "" {
		kubeconfigArgs = append(kubeconfigArgs, formatKubeletFlag("kubeconfig", in.KubeletKubeconfigPath))
	}

	var configArgs []string
	if in.KubeletConfigPath != "" {
		configArgs = append(configArgs, formatKubeletFlag("config", in.KubeletConfigPath))
	}

	var nvkeArgs []string
	if in.KubeletDropInDir != "" {
		nvkeArgs = append(nvkeArgs, formatKubeletFlag("config-dir", in.KubeletDropInDir))
	}
	if in.NodeName != "" {
		nvkeArgs = append(nvkeArgs, formatKubeletFlag(hostnameOverrideFlag, in.NodeName))
	}
	for _, a := range in.KubeletExtraArgs {
		if a.Name == "" {
			continue
		}
		nvkeArgs = append(nvkeArgs, formatKubeletFlag(a.Name, ptr.Deref(a.Value, "")))
	}

	// EnvironmentFile=- ignores a missing file while preserving host $KUBELET_EXTRA_ARGS.
	// Empty ExecStart= resets any earlier drop-in (such as 10-kubeadm.conf) before setting ours.
	lines := []string{
		"[Service]",
		`Environment="KUBELET_KUBECONFIG_ARGS=` + formatSystemdArgs(kubeconfigArgs) + `"`,
		`Environment="KUBELET_CONFIG_ARGS=` + formatSystemdArgs(configArgs) + `"`,
		`Environment="KUBELET_NVKE_ARGS=` + formatSystemdArgs(nvkeArgs) + `"`,
		"EnvironmentFile=-/etc/default/kubelet",
		"ExecStart=",
		"ExecStart=/usr/bin/kubelet $KUBELET_KUBECONFIG_ARGS $KUBELET_CONFIG_ARGS $KUBELET_NVKE_ARGS $KUBELET_EXTRA_ARGS",
	}
	return strings.Join(lines, "\n") + "\n"
}

const bootstrapScriptVarsSentinel = "# __NVKE_BOOTSTRAP_VARS__"

//go:embed bootstrap-worker.sh
var bootstrapWorkerScript string

// BootstrapScriptInput holds inputs for rendering the worker join script.
type BootstrapScriptInput struct {
	CACertPath                 string
	BootstrapKubeconfigPath    string
	KubeletKubeconfigPath      string
	KubeletConfigPath          string
	KubeletDropInDir           string
	CRISocket                  string
	NodeName                   string
	CleanupBootstrapKubeconfig bool
	DisableAfterJoin           bool
}

// RenderBootstrapScript renders the worker bootstrap shell script executed by cloud-init.
func RenderBootstrapScript(in BootstrapScriptInput) string {
	vars := []string{
		"CA_CERT_PATH=" + shellSingleQuote(in.CACertPath),
		"BOOTSTRAP_KUBECONFIG=" + shellSingleQuote(in.BootstrapKubeconfigPath),
		"KUBELET_KUBECONFIG=" + shellSingleQuote(in.KubeletKubeconfigPath),
		"KUBELET_CONFIG=" + shellSingleQuote(in.KubeletConfigPath),
		"KUBELET_DROPIN_DIR=" + shellSingleQuote(in.KubeletDropInDir),
		"CRI_SOCKET_PATH=" + shellSingleQuote(unixSocketPath(in.CRISocket)),
		"NODE_NAME=" + shellSingleQuote(in.NodeName),
		"CLEANUP_BOOTSTRAP_KUBECONFIG=" + strconv.FormatBool(in.CleanupBootstrapKubeconfig),
		"DISABLE_REGISTRATION_AFTER_JOIN=" + strconv.FormatBool(in.DisableAfterJoin),
	}

	return strings.Replace(bootstrapWorkerScript, bootstrapScriptVarsSentinel, strings.Join(vars, "\n"), 1)
}

func formatKubeletFlag(name, value string) string {
	token := "--" + name
	if value != "" {
		token += "=" + value
	}
	return token
}

func formatSystemdArgs(args []string) string {
	s := strings.Join(args, " ")
	s = strings.ReplaceAll(s, `%`, `%%`)
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func unixSocketPath(endpoint string) string {
	if endpoint == "" {
		return ""
	}
	if after, ok := strings.CutPrefix(endpoint, "unix://"); ok {
		return after
	}
	if strings.HasPrefix(endpoint, "/") {
		return endpoint
	}
	return ""
}
