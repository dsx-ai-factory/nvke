// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cloudinit

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v4"
)

func TestInjectDiagUser(t *testing.T) {
	t.Run("plain cloud-config adds default and diag user", func(t *testing.T) {
		userData := "#cloud-config\npackages:\n  - curl\n"
		result := InjectDiagUser(userData, "nico-diag", "secret")

		require.True(t, strings.HasPrefix(result, "#cloud-config\n"))
		var cfg map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(strings.TrimPrefix(result, "#cloud-config\n")), &cfg))
		require.Equal(t, true, cfg["ssh_pwauth"])

		users, ok := cfg["users"].([]any)
		require.True(t, ok)
		require.Len(t, users, 2)
		require.Equal(t, "default", users[0])
		diag, ok := users[1].(map[string]any)
		require.True(t, ok)
		require.Equal(t, "nico-diag", diag["name"])
		require.Equal(t, "secret", diag["plain_text_passwd"])
	})

	t.Run("appends to existing users", func(t *testing.T) {
		userData := "#cloud-config\nusers:\n  - name: admin\n"
		result := InjectDiagUser(userData, "nico-diag", "secret")

		var cfg map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(strings.TrimPrefix(result, "#cloud-config\n")), &cfg))
		users, ok := cfg["users"].([]any)
		require.True(t, ok)
		require.Len(t, users, 2)
	})

	t.Run("preserves jinja template header and leading set comment", func(t *testing.T) {
		userData := "## template: jinja\n#cloud-config\n\n# {% set nvke = {\"cluster_name\":\"test\"} %}\nhostname: \"{{ ds.meta_data.local_hostname }}\"\nruncmd:\n  - echo hi\n"
		result := InjectDiagUser(userData, "nico-diag", "secret")

		wantPrefix := "## template: jinja\n#cloud-config\n\n# {% set nvke = {\"cluster_name\":\"test\"} %}\n"
		require.True(t, strings.HasPrefix(result, wantPrefix), "got:\n%s", result)
		require.Equal(t, 1, strings.Count(result, "#cloud-config"))

		var cfg map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(strings.TrimPrefix(result, wantPrefix)), &cfg))
		require.Equal(t, "{{ ds.meta_data.local_hostname }}", cfg["hostname"])
		require.Equal(t, true, cfg["ssh_pwauth"])
		users, ok := cfg["users"].([]any)
		require.True(t, ok)
		require.Len(t, users, 2)
	})

	t.Run("preserves quotes inside jinja expressions", func(t *testing.T) {
		userData := strings.Join([]string{
			"## template: jinja",
			"#cloud-config",
			`hostname: "{{ ds.meta_data.local_hostname | default('node') }}"`,
			`fqdn: '{{ ds.meta_data.local_hostname | default("node") }}'`,
			"",
		}, "\n")
		result := InjectDiagUser(userData, "nico-diag", "secret")

		require.Contains(t, result, `"{{ ds.meta_data.local_hostname | default('node') }}"`)
		require.Contains(t, result, `'{{ ds.meta_data.local_hostname | default("node") }}'`)
		require.NotContains(t, result, "''node''")
		require.NotContains(t, result, `\"node\"`)
	})

	t.Run("header only cloud-config", func(t *testing.T) {
		userData := "## template: jinja\n#cloud-config"
		result := InjectDiagUser(userData, "nico-diag", "secret")

		wantPrefix := "## template: jinja\n#cloud-config\n"
		require.True(t, strings.HasPrefix(result, wantPrefix), "got:\n%s", result)
		var cfg map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(strings.TrimPrefix(result, wantPrefix)), &cfg))
		require.Equal(t, true, cfg["ssh_pwauth"])
	})

	t.Run("non cloud-config returned unchanged", func(t *testing.T) {
		for _, userData := range []string{
			"#!/bin/bash\necho hello\n",
			"## template: jinja\n#!/bin/bash\necho {{ v1.instance_id }}\n",
			"#cloud-config-archive\n- type: text/cloud-config\n",
		} {
			require.Equal(t, userData, InjectDiagUser(userData, "nico-diag", "secret"))
		}
	})
}
