// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
package config

import (
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParseContainerNodeShmSize(t *testing.T) {
	for name, tc := range map[string]struct{ env, want string }{
		"unset":           {"", "16g"},
		"whitespace only": {"  ", "16g"},
		"override":        {"32g", "32g"},
		"padded override": {" 8g ", "8g"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NICO_VMS_VM_BACKEND", "mock")
			t.Setenv("NICO_CONTAINERS_ENABLED", "true")
			t.Setenv("NICO_CONTAINERS_NODE_SHM_SIZE", tc.env)
			cfg, err := Parse(slog.Default())
			require.NoError(t, err)
			require.Equal(t, tc.want, cfg.ContainerNodeShmSize)
		})
	}
}

func TestEnvOrDefaultTrimsWhitespace(t *testing.T) {
	t.Setenv("NICO_TEST_STR", " value ")
	t.Setenv("NICO_TEST_INT", " 7 ")
	t.Setenv("NICO_TEST_DUR", " 5s ")

	require.Equal(t, "value", envOrDefault("NICO_TEST_STR", "d"))
	n, err := envOrDefaultInt("NICO_TEST_INT", 1)
	require.NoError(t, err)
	require.Equal(t, 7, n)
	d, err := envOrDefaultDuration("NICO_TEST_DUR", "1s")
	require.NoError(t, err)
	require.Equal(t, 5*time.Second, d)
}
