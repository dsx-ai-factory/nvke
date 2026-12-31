// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkectl

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain clears the SPIRE CA variables an operator's shell may export, so
// specs without spire.upstreamCA load as the tests expect; the infra provider,
// SPIRE address and node list overrides, which turn every spec into a nico one
// or reject it; the controller port and the bootstrap cluster name, which the
// tests expect at their defaults; and the credentials' NKECTL_ aliases, which a
// test blanking an NVKECTL_ name would fall back to.
func TestMain(m *testing.M) {
	for _, name := range []string{
		"NVKECTL_SPIRE_CA_CERT_FILE", "NVKECTL_SPIRE_CA_KEY_FILE",
		"NKECTL_SPIRE_CA_CERT_FILE", "NKECTL_SPIRE_CA_KEY_FILE",
		"SPIRE_CA_CERT_FILE", "SPIRE_CA_KEY_FILE",
		"NKECTL_NICO_TOKEN", "NKECTL_NODE_USER", "NKECTL_NODE_PASSWORD", "NKECTL_DATABASE_PASSWORD",
		"NVKECTL_INFRA_PROVIDER", "NKECTL_INFRA_PROVIDER",
		"NVKECTL_SPIRE_EXTERNAL_ADDRESS", "NKECTL_SPIRE_EXTERNAL_ADDRESS",
		"NKECTL_NICO_CREDENTIALS",
		"NVKECTL_NICO_ALLOW_INSECURE_ENDPOINT", "NKECTL_NICO_ALLOW_INSECURE_ENDPOINT",
		"NVKECTL_BOOTSTRAP_CLUSTER_NAME", "NKECTL_BOOTSTRAP_CLUSTER_NAME",
		"NVKECTL_CLUSTER_NODES", "NKECTL_CLUSTER_NODES",
		"NVKECTL_NVKE_CONTROLLER_PORT", "NVKECTL_CONTROLLER_PORT", "NKECTL_CONTROLLER_PORT",
		"NVKECTL_BUNDLE_SIGNER_KEY", "NVKECTL_ALLOW_UNSIGNED_LOCAL_BUNDLE", "NVKECTL_ENABLE_INSTALL_MANIFEST",
		"NVKECTL_NVKE_CONTROLLER_IMAGE", "NVKECTL_CAPI_PROVISIONED_IMAGE", "NKECTL_CAPI_PROVISIONED_IMAGE",
	} {
		_ = os.Unsetenv(name)
	}
	// The machine running the tests may have nerdctl's configs in the real
	// directory, which the bootstrap preflight would rightly refuse.
	sharedCNIConfDir = filepath.Join(os.TempDir(), "nvkectl-no-such-cni-conf-dir")
	// Use real file locks without contending with bootstrap or other test runs.
	lockRoot, err := os.MkdirTemp("", "nvkectl-bootstrap-locks-")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(lockRoot) }()
	bootstrapLockRoot = lockRoot
	// The nico provider is feature-flagged; most tests exercise it.
	_ = os.Setenv("NVKECTL_ENABLE_NICO", "1")
	m.Run()
}
