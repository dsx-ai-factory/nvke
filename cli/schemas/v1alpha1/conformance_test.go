// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestInstallContracts(t *testing.T) {
	t.Parallel()

	const (
		manifestSchema = "install-manifest.schema.yaml"
		planeSchema    = "management-plane.schema.yaml"
		manifestFile   = "../../examples/install-manifest.yaml"
		planeFile      = "../../examples/management-plane.yaml"
	)

	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	for _, path := range []string{manifestSchema, planeSchema} {
		require.NoError(t, compiler.AddResource(path, readYAML(t, path)))
	}
	publish, err := compiler.Compile(manifestSchema)
	require.NoError(t, err)
	bootstrap, err := compiler.Compile(manifestSchema + "#bootstrap")
	require.NoError(t, err)
	managementPlane, err := compiler.Compile(planeSchema)
	require.NoError(t, err)

	t.Run("resolved setting sources", func(t *testing.T) {
		from, err := compiler.Compile(manifestSchema + "#/$defs/resolvedSetting/properties/from")
		require.NoError(t, err)
		require.NotNil(t, from.Enum)
		for _, value := range from.Enum.Values {
			source, ok := value.(string)
			require.True(t, ok, "expected a source name, got %v", value)
			t.Run(source, func(t *testing.T) {
				if strings.HasPrefix(source, "builtin.") {
					require.True(t, strings.HasPrefix(source, "builtin.managementPlane.") || strings.HasPrefix(source, "builtin.seed."),
						"builtin source %q must identify its cluster", source)
					return
				}
				field := managementPlane.Properties["spec"]
				require.NotNil(t, field)
				for segment := range strings.SplitSeq(source, ".") {
					for field.Ref != nil {
						field = field.Ref
					}
					field = field.Properties[segment]
					require.NotNil(t, field, "ManagementPlane.spec has no field path %q (missing %q)", source, segment)
				}
			})
		}

		for _, tc := range []struct {
			name, role, provider, allowed, rejected string
		}{
			{"management plane name", "managementPlaneBundle", "provisioned", "builtin.managementPlane.name", "clusterName"},
			{"seed name", "seedBundle", "provisioned", "builtin.seed.name", "bootstrap.clusterName"},
			{"control plane endpoint", "managementPlaneBundle", "provisioned", "builtin.managementPlane.controlPlaneEndpoint", "managementPlane.controlPlaneEndpoint"},
			{"node thumbprints", "seedBundle", "provisioned", "builtin.managementPlane.tpmEkThumbprints", "cluster.tpmEkThumbprints"},
			{"seed TPM attestor", "seedBundle", "provisioned", "builtin.seed.tpmAttestorEnabled", "spire.tpmAttestorEnabled"},
			{"seed excludes the management endpoint", "seedBundle", "provisioned", "builtin.managementPlane.name", "builtin.managementPlane.controlPlaneEndpoint"},
			{"management plane excludes OIDC providers", "managementPlaneBundle", "provisioned", "spire.trustDomain", "cluster.oidcProviders"},
			{"NICo seed excludes provisioned node thumbprints", "seedBundle", "nico", "builtin.seed.tpmAttestorEnabled", "builtin.managementPlane.tpmEkThumbprints"},
			{"provisioned seed excludes NICo SPIRE address", "seedBundle", "provisioned", "spire.trustDomain", "spire.externalAddress"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				manifest := readYAML(t, manifestFile)
				spec := objectField(t, manifest, "spec")
				spec["bootstrapInfraProvider"] = tc.provider
				setting := map[string]any{
					"from": tc.allowed,
					"to":   map[string]any{"component": "example", "path": "value"},
				}
				objectField(t, spec, tc.role)["installTimeSettings"] = []any{setting}
				require.NoError(t, bootstrap.Validate(manifest), "allowed source %q", tc.allowed)
				setting["from"] = tc.rejected
				require.Error(t, bootstrap.Validate(manifest), "invalid source %q", tc.rejected)
			})
		}
	})

	t.Run("examples", func(t *testing.T) {
		manifest := readYAML(t, manifestFile)
		require.NoError(t, publish.Validate(manifest))
		require.NoError(t, bootstrap.Validate(manifest))
		require.Contains(t, objectField(t, manifest, "spec"), "managementPlaneBundle")

		plane := readYAML(t, planeFile)
		require.NoError(t, managementPlane.Validate(plane))
		raw, err := os.ReadFile(manifestFile)
		require.NoError(t, err)
		wantRef := fmt.Sprintf("file:./install-manifest.yaml@sha256:%x", sha256.Sum256(raw))
		require.Equal(t, wantRef, objectField(t, plane, "spec")["installManifestRef"])
	})

	t.Run("InstallManifest fields", func(t *testing.T) {
		unknownSource := map[string]any{
			"from": "constant", "value": "250m", "type": "quantity",
			"to": map[string]any{"component": "nvke-controller", "path": "resources.requests.cpu"},
		}
		cpu := map[string]any{"component": "nvke-controller", "path": "resources.requests.cpu"}
		trustDomain := map[string]any{
			"from": "spire.trustDomain",
			"to":   map[string]any{"component": "spire", "path": "global.spire.trustDomain"},
		}
		wrongValueType := map[string]any{"from": "literal", "type": "quantity", "value": true, "to": cpu}
		unknownProperty := map[string]any{"from": "literal", "type": "quantity", "value": "250m", "to": cpu, "unit": "cores"}
		quantity := func(value string) map[string]any {
			return map[string]any{"from": "literal", "type": "quantity", "value": value, "to": cpu}
		}
		emptyPathSegment := map[string]any{
			"from": "spire.trustDomain",
			"to":   map[string]any{"component": "spire", "path": "global..trustDomain"},
		}
		settings := "spec.managementPlaneBundle.installTimeSettings"
		checkExampleFields(t, manifestFile, []fieldCase{
			{"single setting", settings, []any{trustDomain}, true},
			{"repeated setting", settings, []any{trustDomain, trustDomain}, false},
			{"literal value of the wrong type", settings, []any{wrongValueType}, false},
			{"literal with an unknown property", settings, []any{unknownProperty}, false},
			{"empty path segment", settings, []any{emptyPathSegment}, false},
			{"unknown kind", "kind", "NVKEInstallManifest", false},
			{"tagged bundle", "spec.seedBundle.location", "oci://registry.example/nvke/seed:latest", false},
			{"tag inside repository path", "spec.seedBundle.location", "oci://registry.example/nvke:tag/seed", false},
			{"registry host without dot or port", "spec.seedBundle.location", "oci://registry/nvke/install-seed", false},
			{"single-label host without port", "spec.seedBundle.location", "oci://localhost/nvke/install-seed", false},
			{"single-label host with port", "spec.seedBundle.location", "oci://localhost:5000/nvke/install-seed", true},
			{"IPv6 host with port", "spec.seedBundle.location", "oci://[::1]:5000/nvke/install-seed", true},
			{"nested local archive", "spec.seedBundle.location", "file:./bundles/seed.tar.gz", true},
			{"local archive traverses parent", "spec.seedBundle.location", "file:./bundles/../seed.tar.gz", false},
			{"unknown source name", "spec.managementPlaneBundle.installTimeSettings", []any{unknownSource}, false},
			{"quantity with a binary suffix", settings, []any{quantity("512Mi")}, true},
			{"fractional quantity", settings, []any{quantity("0.5")}, true},
			{"quantity that is not a number", settings, []any{quantity("abc")}, false},
			{"zero quantity", settings, []any{quantity("0")}, false},
			{"negative quantity", settings, []any{quantity("-1")}, false},
		}, publish, bootstrap)
	})

	t.Run("ManagementPlane fields", func(t *testing.T) {
		pin := "@sha256:" + strings.Repeat("a", 64)
		badIP := map[string]any{"name": "node1", "ip": "invalid"}
		emptyThumbprint := map[string]any{"name": "node1", "ip": "192.0.2.1", "tpmEkThumbprint": ""}
		oidcProvider := func(discoveryURL string) map[string]any {
			provider := map[string]any{
				"name": "example", "issuerURL": "https://idp.example", "audiences": []any{"nvke"},
				"usernameClaim": "sub", "usernamePrefix": "", "caBundle": "certificate",
			}
			if discoveryURL != "" {
				provider["discoveryURL"] = discoveryURL
			}
			return provider
		}
		issuer := func(issuerURL string) map[string]any {
			provider := oidcProvider("")
			provider["issuerURL"] = issuerURL
			return provider
		}
		oidcProviders := func(count int) []any {
			providers := make([]any, count)
			for i := range providers {
				providers[i] = oidcProvider("")
			}
			return providers
		}
		loadBalancer := func(mode, field, address string) map[string]any {
			return map[string]any{mode: map[string]any{field: address}}
		}
		twoModes := loadBalancer("kubeVIP", "vip", "192.0.2.10")
		twoModes["firstMachineIP"] = map[string]any{}
		checkExampleFields(t, planeFile, []fieldCase{
			{"name of 55 characters", "metadata.name", strings.Repeat("a", 55), true},
			{"name longer than 55 characters", "metadata.name", strings.Repeat("a", 56), false},
			{"trust domain with an underscore", "spec.spire.trustDomain", "bad_domain.example", false},
			{"five OIDC providers", "spec.cluster.oidcProviders", oidcProviders(5), true},
			{"six OIDC providers", "spec.cluster.oidcProviders", oidcProviders(6), false},
			{"HTTPS discovery URL", "spec.cluster.oidcProviders", []any{oidcProvider("https://idp.example/discovery")}, true},
			{"HTTP discovery URL", "spec.cluster.oidcProviders", []any{oidcProvider("http://idp.example/discovery")}, false},
			{"unknown kind", "kind", "NVKEManagementPlane", false},
			{"nested local manifest", "spec.installManifestRef", "file:./manifests/install.yaml" + pin, true},
			{"manifest path traverses parent", "spec.installManifestRef", "file:./manifests/../install.yaml" + pin, false},
			{"registry host without dot or port", "spec.installManifestRef", "oci://registry/nvke/install-seed" + pin, false},
			{"single-label host without port", "spec.installManifestRef", "oci://localhost/nvke/install-seed" + pin, false},
			{"single-label host with port", "spec.installManifestRef", "oci://localhost:5000/nvke/install-seed" + pin, true},
			{"IPv6 host with port", "spec.installManifestRef", "oci://[::1]:5000/nvke/install-seed" + pin, true},
			{"missing Kubernetes version", "spec.cluster.k8sVersion", nil, false},
			{"missing pod range", "spec.cluster.podCidr", nil, false},
			{"missing service range", "spec.cluster.serviceCidr", nil, false},
			{"empty CNI", "spec.cluster.cniName", "", false},
			{"invalid node IP", "spec.cluster.nodes", []any{badIP}, false},
			{"empty thumbprint", "spec.cluster.nodes", []any{emptyThumbprint}, false},
			{"external load balancer", "spec.cluster.loadBalancer", loadBalancer("external", "host", "192.0.2.10"), true},
			{"first machine IP", "spec.cluster.loadBalancer", map[string]any{"firstMachineIP": map[string]any{}}, true},
			{"empty kube-vip address", "spec.cluster.loadBalancer", loadBalancer("kubeVIP", "vip", ""), false},
			{"IPv6 kube-vip address", "spec.cluster.loadBalancer", loadBalancer("kubeVIP", "vip", "2001:db8::1"), false},
			{"external load balancer without a host", "spec.cluster.loadBalancer", map[string]any{"external": map[string]any{}}, false},
			{"load balancer without a mode", "spec.cluster.loadBalancer", map[string]any{}, false},
			{"two load balancer modes", "spec.cluster.loadBalancer", twoModes, false},
			{"control plane VIP outside the load balancer", "spec.cluster.controlPlaneVIP", "192.0.2.10", false},
			{"empty SPIRE external address", "spec.spire.externalAddress", "", false},
			{"issuer URL without a host", "spec.cluster.oidcProviders", []any{issuer("https://")}, false},
			{"issuer URL with a space", "spec.cluster.oidcProviders", []any{issuer("https://not a host")}, false},
			{"empty node agent port", "spec.cluster.nodeAgentPort", "", false},
			{"zero node agent port", "spec.cluster.nodeAgentPort", "0", false},
			{"lowest node agent port", "spec.cluster.nodeAgentPort", 1, true},
			{"highest node agent port", "spec.cluster.nodeAgentPort", "65535", true},
			{"quoted port exceeds limit", "spec.cluster.nodeAgentPort", "65536", false},
			{"numeric port exceeds limit", "spec.cluster.nodeAgentPort", 65536, false},
		}, managementPlane)
	})

	t.Run("single provisioned node without a load balancer", func(t *testing.T) {
		plane := readYAML(t, planeFile)
		cluster := objectField(t, objectField(t, plane, "spec"), "cluster")
		cluster["nodes"] = []any{map[string]any{"name": "node1", "ip": "192.0.2.1"}}
		delete(cluster, "loadBalancer")
		require.NoError(t, managementPlane.Validate(plane))
	})

	for _, tc := range []struct{ name, role string }{
		{"seed-only manifest", "seedBundle"},
		{"full manifest", "managementPlaneBundle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := readYAML(t, manifestFile)
			spec := objectField(t, manifest, "spec")
			if tc.role == "seedBundle" {
				delete(spec, "managementPlaneBundle")
			}
			setting := map[string]any{
				"from": "literal",
				"type": "quantity",
				"to":   map[string]any{"component": "nvke-controller", "path": "resources.requests.cpu"},
			}
			objectField(t, spec, tc.role)["installTimeSettings"] = []any{setting}

			require.NoError(t, publish.Validate(manifest), "the release producer may omit the literal value")
			require.Error(t, bootstrap.Validate(manifest), "bootstrap requires the literal value")

			setting["value"] = nil
			require.NoError(t, publish.Validate(manifest), "the release producer may leave the literal null")
			require.Error(t, bootstrap.Validate(manifest), "bootstrap rejects null")

			setting["value"] = "250m"
			require.NoError(t, publish.Validate(manifest))
			require.NoError(t, bootstrap.Validate(manifest))
		})
	}
}

type fieldCase struct {
	name, path string
	value      any // nil removes the property from the example.
	valid      bool
}

func checkExampleFields(t *testing.T, file string, cases []fieldCase, schemas ...*jsonschema.Schema) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := readYAML(t, file)
			parent := doc
			keys := strings.Split(tc.path, ".")
			for _, key := range keys[:len(keys)-1] {
				parent = objectField(t, parent, key)
			}
			key := keys[len(keys)-1]
			if tc.value == nil {
				require.Contains(t, parent, key)
				delete(parent, key)
			} else {
				parent[key] = tc.value
			}
			for _, schema := range schemas {
				err := schema.Validate(doc)
				if tc.valid {
					require.NoError(t, err, "%s in %s", tc.path, schema.Location)
				} else {
					require.Error(t, err, "%s in %s", tc.path, schema.Location)
				}
			}
		})
	}
}

func readYAML(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, yaml.UnmarshalStrict(data, &doc), "decoding %s", path)
	return doc
}

func objectField(t *testing.T, doc map[string]any, key string) map[string]any {
	t.Helper()
	object, ok := doc[key].(map[string]any)
	require.True(t, ok, "expected %s to be an object, got %T", key, doc[key])
	return object
}
