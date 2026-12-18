// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nvkenodesysconfig_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

func TestPostinstAppliesInotify(t *testing.T) {
	for _, tt := range []struct {
		name           string
		args           []string
		systemdRunning bool
		sysctlExit     int
		wantApply      bool
	}{
		{name: "install", args: []string{"configure"}, systemdRunning: true, wantApply: true},
		{name: "upgrade", args: []string{"configure", "0.1.0"}, systemdRunning: true, wantApply: true},
		{name: "reinstall", args: []string{"configure", "0.1.1"}, systemdRunning: true, wantApply: true},
		{name: "image without systemd", args: []string{"configure"}},
		{name: "abort upgrade", args: []string{"abort-upgrade", "0.1.0"}, systemdRunning: true},
		{name: "apply failure warns", args: []string{"configure", "0.1.0"}, systemdRunning: true, sysctlExit: 17, wantApply: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			require.NoError(t, os.MkdirAll(bin, 0o755))
			for _, name := range []string{"systemd-sysusers", "systemd-tmpfiles", "deb-systemd-helper"} {
				require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755))
			}
			calls := filepath.Join(root, "sysctl-args")
			sysctl := filepath.Join(bin, "systemd-sysctl")
			stub := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" >\"$SYSCTL_CALLS\"\nexit %d\n", tt.sysctlExit)
			require.NoError(t, os.WriteFile(sysctl, []byte(stub), 0o755))
			systemdDir := filepath.Join(root, "run", "systemd", "system")
			if tt.systemdRunning {
				require.NoError(t, os.MkdirAll(systemdDir, 0o755))
			}
			source, err := os.ReadFile(filepath.Join("..", "packaging", "postinst"))
			require.NoError(t, err)
			// Redirect absolute host paths into the fixture, as in the agent's
			// migration tests. The package script itself has no test-only knobs.
			require.Contains(t, string(source), "/run/systemd/system")
			require.Contains(t, string(source), "/lib/systemd/systemd-sysctl")
			script := strings.NewReplacer(
				"/run/systemd/system", systemdDir,
				"/lib/systemd/systemd-sysctl", sysctl,
			).Replace(string(source))
			postinst := filepath.Join(root, "postinst")
			require.NoError(t, os.WriteFile(postinst, []byte(script), 0o755))
			out, err := (runner.Exec{}).Run(t.Context(), runner.Cmd{
				Name: "sh",
				// Capture successful postinst warnings, which are on stderr.
				Args: append([]string{"-c", `exec /bin/sh "$@" 2>&1`, "postinst-test", postinst}, tt.args...),
				Env:  append(os.Environ(), "PATH="+bin, "SYSCTL_CALLS="+calls),
			})
			require.NoError(t, err, "%s", out)
			if tt.sysctlExit != 0 {
				assert.Contains(t, string(out), "warning: could not apply inotify settings")
				assert.Contains(t, string(out), "boot will retry the persisted configuration")
			}
			if tt.wantApply {
				args, err := os.ReadFile(calls)
				require.NoError(t, err)
				// No file argument: preserve sysctl.d ordering and site overrides.
				assert.Equal(t, "--prefix=fs/inotify\n", string(args))
			} else {
				assert.NoFileExists(t, calls)
			}
		})
	}
}
