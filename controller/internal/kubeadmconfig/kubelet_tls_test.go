// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	cliflag "k8s.io/component-base/cli/flag"
)

// cis4212KubeletCipherSuites are the names CIS check 4.2.12 accepts in the
// kubelet's tlsCipherSuites, as kube-bench v0.17.0's cfg/cis-2.0/node.yaml
// lists them. A name outside the list fails the check even when it means an
// accepted suite.
var cis4212KubeletCipherSuites = []string{
	"TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256",
	"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256",
	"TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305",
	"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384",
	"TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305",
	"TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384",
}

func TestKubeletTLSCipherSuitesUseTheNamesCIS4212Accepts(t *testing.T) {
	for _, suite := range kubeletTLSCipherSuites() {
		assert.Contains(t, cis4212KubeletCipherSuites, suite)
	}
}

// TestKubeletTLSCipherSuitesAreTheAEADForwardSecretSuites checks the suites
// the kubelet accepts, not their names: it parses them as the kubelet does.
func TestKubeletTLSCipherSuitesAreTheAEADForwardSecretSuites(t *testing.T) {
	ids, err := cliflag.TLSCipherSuites(kubeletTLSCipherSuites())
	require.NoError(t, err)
	assert.ElementsMatch(t, []uint16{
		tls.TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384,
		tls.TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256,
		tls.TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256,
		tls.TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256,
	}, ids)
}
