// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package files_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

func TestInotifyImageDefaults(t *testing.T) {
	content, err := os.ReadFile(filepath.Join("..", "50-nvke-inotify.conf"))
	require.NoError(t, err)
	assert.Equal(t, []string{
		"fs.inotify.max_user_instances = 8192",
		"fs.inotify.max_user_watches = 1048576",
		"fs.inotify.max_queued_events = 65536",
	}, settings(string(content)))
}

func TestInotifyBootCheck(t *testing.T) {
	for _, tt := range []struct {
		name      string
		instances string
		watches   string
		queue     string
		wantError string
	}{
		{name: "image defaults", instances: "8192", watches: "1048576", queue: "65536"},
		{name: "higher site limits", instances: "16384", watches: "2097152", queue: "131072"},
		{name: "legacy instance limit", instances: "1024", watches: "1048576", queue: "65536", wantError: "max_user_instances"},
		{name: "low watch limit", instances: "8192", watches: "8192", queue: "65536", wantError: "max_user_watches"},
		{name: "low queue limit", instances: "8192", watches: "1048576", queue: "16384", wantError: "max_queued_events"},
		{name: "missing kernel key", instances: "8192", watches: "1048576", wantError: "max_queued_events"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			proc := t.TempDir()
			for key, value := range map[string]string{
				"max_user_instances": tt.instances,
				"max_user_watches":   tt.watches,
				"max_queued_events":  tt.queue,
			} {
				if value != "" {
					require.NoError(t, os.WriteFile(filepath.Join(proc, key), []byte(value+"\n"), 0o600))
				}
			}
			config, err := filepath.Abs(filepath.Join("..", "50-nvke-inotify.conf"))
			require.NoError(t, err)
			out, err := (runner.Exec{}).Run(t.Context(), runner.Cmd{
				Name: "bash",
				Args: []string{filepath.Join("..", "..", "packer", "scripts", "check-inotify.sh")},
				Env:  append(os.Environ(), "INOTIFY_CONFIG="+config, "INOTIFY_PROC_DIR="+proc),
			})
			if tt.wantError == "" {
				require.NoError(t, err, string(out))
				assert.Contains(t, string(out), "effective limits meet the image defaults")
			} else {
				require.Error(t, err, string(out))
				assert.ErrorContains(t, err, tt.wantError)
			}
		})
	}
}
