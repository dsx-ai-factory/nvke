// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helmfile_test

import (
	"archive/tar"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile"
	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile/helmfiletest"
)

// unpackBundleWithValues unpacks a bundle whose release postgres has default values in its chart,
// a values file and inline values.
func unpackBundleWithValues(t *testing.T) string {
	t.Helper()
	chart := string(helmfiletest.BundleArchive(t,
		helmfiletest.TarMember{Name: "postgresql/Chart.yaml", Data: "apiVersion: v2\nname: postgresql\nversion: 0.0.0\n", Type: tar.TypeReg},
		helmfiletest.TarMember{
			Name: "postgresql/values.yaml", Type: tar.TypeReg,
			Data: "env:\n  - name: FROM_CHART\n    value: chart\nextraEnv:\n  - name: KEPT\n    value: chart\n  - name: PORT\n    value: chart\nsidecars: {}\n",
		},
	))
	members := helmfiletest.BundleMembers(chart)
	members[0].Data += "    values:\n      - values/postgres.yaml\n      - auth:\n          username: bundle\n"
	members = append(members, helmfiletest.TarMember{
		Name: "values/postgres.yaml", Type: tar.TypeReg,
		Data: "env:\n  - name: FROM_FILE\n    value: file\n  - name: PORT\n    valueFrom:\n      fieldRef:\n        fieldPath: status.hostIP\n",
	})
	dir := filepath.Join(t.TempDir(), "bundle")
	_, err := helmfile.Unpack(t.Context(), helmfiletest.BundleArchive(t, members...), dir)
	require.NoError(t, err)
	return dir
}

func TestSetValues(t *testing.T) {
	dir := unpackBundleWithValues(t)
	require.NoError(t, helmfile.SetValues(dir, map[string]map[string]any{"postgres": {
		"auth.username":              "site",
		"primary.resources.limits":   map[string]any{"cpu": "250m"},
		"tls.enabled":                true,
		"hashes":                     []string{"a", "b"},
		"env[name=PORT].value":       "15005",
		"env[name=ADDED].value":      "added",
		"extraEnv[name=PORT].value":  "15006",
		"unsetEnv[name=FIRST].value": "first",
	}}))

	var config struct {
		Releases []struct {
			Name   string
			Values []yaml.Node
		}
	}
	raw, err := os.ReadFile(filepath.Join(dir, helmfile.Entrypoint))
	require.NoError(t, err)
	require.NoError(t, yaml.Unmarshal(raw, &config))
	releaseValues := config.Releases[0].Values
	require.Len(t, releaseValues, 3)
	require.Equal(t, "values/install-time-postgres.yaml", releaseValues[2].Value, "the set values are the last entry, which wins")

	raw, err = os.ReadFile(filepath.Join(dir, releaseValues[2].Value))
	require.NoError(t, err)
	require.YAMLEq(t, `
auth: {username: site}
primary: {resources: {limits: {cpu: 250m}}}
tls: {enabled: true}
hashes: [a, b]
# The values file sets env, so the chart's default entries are not in effect.
env:
  - {name: FROM_FILE, value: file}
  - {name: PORT, value: "15005"}
  - {name: ADDED, value: added}
extraEnv:
  - {name: KEPT, value: chart}
  - {name: PORT, value: "15006"}
unsetEnv:
  - {name: FIRST, value: first}
`, string(raw))
}

func TestSetValuesRejects(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values map[string]map[string]any
		want   string
	}{
		{"a release that the bundle does not have", map[string]map[string]any{"spire": {"a": 1}}, `the bundle has no release "spire"`},
		{"a path below another set value", map[string]map[string]any{"postgres": {"auth": "x", "auth.username": "y"}}, "auth.username: another set value holds this path"},
		{"a named entry that is not a string", map[string]map[string]any{"postgres": {"env[name=PORT].value": 15005}}, "a named entry takes a string value, got int"},
		{"a named entry of a value that is not a list", map[string]map[string]any{"postgres": {"sidecars[name=PORT].value": "x"}}, "sidecars is not a list"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := helmfile.SetValues(unpackBundleWithValues(t), tc.values)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
