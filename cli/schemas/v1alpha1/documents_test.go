// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1_test

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/schemas/v1alpha1"
)

func TestDecodeExamples(t *testing.T) {
	raw, err := os.ReadFile("../../examples/install-manifest.yaml")
	require.NoError(t, err)
	manifest, err := v1alpha1.DecodeInstallManifest(raw)
	require.NoError(t, err)
	require.Equal(t, "provisioned", manifest.Spec.BootstrapInfraProvider)
	require.Equal(t, "oci://172.26.0.1:5123/nvke/install-seed", manifest.Spec.SeedBundle.Location)
	require.NotNil(t, manifest.Spec.ManagementPlaneBundle)
	require.Contains(t, manifest.Spec.ManagementPlaneBundle.InstallTimeSettings, v1alpha1.InstallTimeSetting{
		From: "literal", Type: "quantity", Value: "250m",
		To: v1alpha1.SettingDestination{Component: "nvke-controller", Path: "resources.requests.cpu"},
	})

	raw, err = os.ReadFile("../../examples/management-plane.yaml")
	require.NoError(t, err)
	plane, err := v1alpha1.DecodeManagementPlane(raw)
	require.NoError(t, err)
	require.Equal(t, "local-site", plane.Metadata.Name)
	require.True(t, strings.HasPrefix(plane.Spec.InstallManifestRef, "file:./install-manifest.yaml@sha256:"))
	require.Equal(t, "1.37.4", plane.Spec.Cluster["k8sVersion"])
	require.Equal(t, map[string]any{"upstreamCA": true}, plane.Spec.Spire)
}

func TestDecodeRejectsWhatTheSchemaRejects(t *testing.T) {
	manifest, err := os.ReadFile("../../examples/install-manifest.yaml")
	require.NoError(t, err)
	plane, err := os.ReadFile("../../examples/management-plane.yaml")
	require.NoError(t, err)
	wd, err := os.Getwd()
	require.NoError(t, err)

	for _, tc := range []struct {
		name, document, old, replacement, want string
	}{
		{"install manifest with an unknown field", string(manifest), "spec:\n", "spec:\n  release: v1\n", "release"},
		{"install manifest with a literal without a value", string(manifest), "        value: 250m\n", "", "value"},
		{"install manifest with a tagged bundle", string(manifest), "nvke/install-seed\n", "nvke/install-seed:latest\n", "/spec/seedBundle/location"},
		{"install manifest with a duplicate key", string(manifest), "metadata:\n", "metadata:\n  name: other\n", "name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			document := strings.Replace(tc.document, tc.old, tc.replacement, 1)
			require.NotEqual(t, tc.document, document, "the example no longer holds %q", tc.old)
			_, err := v1alpha1.DecodeInstallManifest([]byte(document))
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, err.Error(), wd, "the error names the schema, not a path on this host")
		})
	}
	for _, tc := range []struct {
		name, old, replacement, want string
	}{
		{"management plane with an unknown field", "    podCidr:", "    controlPlaneVIP: 172.26.1.1\n    podCidr:", "controlPlaneVIP"},
		{"management plane with a node address that is not an IP", "ip: 172.26.0.10", "ip: node1.example", "/spec/cluster/nodes/0/ip"},
		{"management plane with an unpinned install manifest", "@sha256:", "@sha1:", "/spec/installManifestRef"},
		{"management plane with a duplicate key", "metadata:\n", "metadata:\n  name: other\n", "name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			document := strings.Replace(string(plane), tc.old, tc.replacement, 1)
			require.NotEqual(t, string(plane), document, "the example no longer holds %q", tc.old)
			_, err := v1alpha1.DecodeManagementPlane([]byte(document))
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestDecodeAcceptsATrailingSeparator(t *testing.T) {
	plane, err := os.ReadFile("../../examples/management-plane.yaml")
	require.NoError(t, err)
	for _, trailer := range []string{"\n---\n", "\n---\n# end\n", "\n...\n"} {
		_, err = v1alpha1.DecodeManagementPlane(append(plane, trailer...))
		require.NoError(t, err, "trailer %q", trailer)
	}
}

func TestDecodeRejectsASecondDocument(t *testing.T) {
	const second = "\n---\nkind: Other\n"
	manifest, err := os.ReadFile("../../examples/install-manifest.yaml")
	require.NoError(t, err)
	_, err = v1alpha1.DecodeInstallManifest(append(manifest, second...))
	require.ErrorContains(t, err, "more than one YAML document")

	plane, err := os.ReadFile("../../examples/management-plane.yaml")
	require.NoError(t, err)
	_, err = v1alpha1.DecodeManagementPlane(append(plane, second...))
	require.ErrorContains(t, err, "more than one YAML document")

	_, err = v1alpha1.DecodeManagementPlane(append(plane, "\n---\nbroken: [\n"...))
	require.Error(t, err, "a second document that does not parse")
}
