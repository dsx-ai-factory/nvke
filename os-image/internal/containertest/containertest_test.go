// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package containertest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBases(t *testing.T) {
	want := []string{"ubuntu:24.04", "ubuntu:26.04"}
	require.Len(t, Bases, len(want))
	for i, base := range Bases {
		name, digest, ok := strings.Cut(base, "@sha256:")
		require.True(t, ok)
		assert.Equal(t, "docker.io/library/"+want[i], name)
		assert.Regexp(t, "^[0-9a-f]{64}$", digest)
		assert.Equal(t, want[i], BaseName(base))
	}
}

func TestParseBasesRejectsInvalidPins(t *testing.T) {
	const from = "FROM docker.io/library/ubuntu:"
	digest := strings.Repeat("a", 64)
	tests := map[string]string{
		"empty":        "# no pins\n",
		"instruction":  "RUN true\n",
		"no stage":     from + "24.04@sha256:" + digest,
		"floating tag": from + "24.04 AS noble",
		"no tag":       "FROM ubuntu@sha256:" + digest + " AS noble",
		"short digest": from + "24.04@sha256:abc AS noble",
		"not hex":      from + "24.04@sha256:" + strings.Repeat("g", 64) + " AS noble",
	}
	for name, input := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := parseBases(input)
			require.ErrorContains(t, err, "bases/Dockerfile")
		})
	}
}

const (
	// infoOK answers `info` and nothing else.
	infoOK = "#!/bin/sh\n[ \"$1\" = info ] || { echo \"unexpected: $*\" >&2; exit 2; }\necho stub info\n"
	// infoFails fails `info` with a message on stderr.
	infoFails = "#!/bin/sh\necho 'stub: cannot connect to the runtime' >&2\nexit 125\n"
	// infoHangs never answers.
	infoHangs = "#!/bin/sh\nexec /bin/sleep 30\n"
)

// stubRuntimes writes executable scripts named after the keys of scripts into
// a new directory and makes it the whole PATH.
func stubRuntimes(t *testing.T, scripts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, script := range scripts {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755))
	}
	t.Setenv("PATH", dir)
	return dir
}

func setRuntimeEnv(t *testing.T, value *string) {
	t.Helper()
	t.Setenv(EnvRuntime, "")
	if value == nil {
		require.NoError(t, os.Unsetenv(EnvRuntime))
		return
	}
	t.Setenv(EnvRuntime, *value)
}

func ptr(s string) *string { return &s }

func TestRuntime(t *testing.T) {
	tests := []struct {
		name     string
		value    *string
		scripts  map[string]string
		timeout  time.Duration
		wantSkip bool
		// wantFatal lists text the failure must contain; empty means success.
		wantFatal []string
		want      string
	}{
		{
			name:     "unset skips",
			scripts:  map[string]string{"podman": infoOK},
			wantSkip: true,
		},
		{
			name:     "empty skips",
			value:    ptr(""),
			scripts:  map[string]string{"podman": infoOK},
			wantSkip: true,
		},
		{
			name:    "podman whose info succeeds",
			value:   ptr("podman"),
			scripts: map[string]string{"podman": infoOK},
			want:    "podman",
		},
		{
			name:    "docker whose info succeeds",
			value:   ptr("docker"),
			scripts: map[string]string{"docker": infoOK},
			want:    "docker",
		},
		{
			name:      "another runtime fails",
			value:     ptr("nerdctl"),
			scripts:   map[string]string{"nerdctl": infoOK},
			wantFatal: []string{EnvRuntime, `"nerdctl"`},
		},
		{
			name:      "runtime not on PATH fails",
			value:     ptr("docker"),
			scripts:   map[string]string{"podman": infoOK},
			wantFatal: []string{EnvRuntime, `"docker"`},
		},
		{
			name:      "failing info fails with its stderr",
			value:     ptr("podman"),
			scripts:   map[string]string{"podman": infoFails},
			wantFatal: []string{EnvRuntime, `"podman"`, "stub: cannot connect to the runtime"},
		},
		{
			name:      "hung info fails after the timeout",
			value:     ptr("podman"),
			scripts:   map[string]string{"podman": infoHangs},
			timeout:   200 * time.Millisecond,
			wantFatal: []string{EnvRuntime, `"podman"`, "did not finish within 200ms"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubRuntimes(t, tt.scripts)
			setRuntimeEnv(t, tt.value)
			timeout := tt.timeout
			if timeout == 0 {
				timeout = infoTimeout
			}
			for call := 1; call <= 2; call++ {
				start := time.Now()
				got, tb := runStub(t, func(tb testing.TB) string { return checkRuntime(tb, timeout) })
				assert.Less(t, time.Since(start), 10*time.Second, "call %d", call)
				switch {
				case tt.wantSkip:
					assert.True(t, tb.Skipped(), "call %d skips", call)
					assert.False(t, tb.Failed(), "call %d", call)
					assert.Contains(t, tb.message(), EnvRuntime, "call %d", call)
				case len(tt.wantFatal) > 0:
					assert.True(t, tb.Failed(), "call %d fails", call)
					assert.False(t, tb.Skipped(), "call %d never skips", call)
					for _, w := range tt.wantFatal {
						assert.Contains(t, tb.message(), w, "call %d", call)
					}
				default:
					assert.False(t, tb.Failed() || tb.Skipped(), "call %d: %s", call, tb.message())
					assert.Equal(t, tt.want, got, "call %d", call)
				}
			}
		})
	}
}

// TestRuntimeCachesOnlySuccess pins that a success is cached by the resolved
// executable and a failure is not.
func TestRuntimeCachesOnlySuccess(t *testing.T) {
	setRuntimeEnv(t, ptr("podman"))
	dir := stubRuntimes(t, map[string]string{"podman": infoFails})
	stub := filepath.Join(dir, "podman")
	call := func() (string, *stubTB) {
		return runStub(t, func(tb testing.TB) string { return Runtime(tb) })
	}

	_, tb := call()
	require.True(t, tb.Failed(), "a failing info fails")

	require.NoError(t, os.WriteFile(stub, []byte(infoOK), 0o755))
	got, tb := call()
	require.False(t, tb.Failed(), "the failure was not cached: %s", tb.message())
	assert.Equal(t, "podman", got)

	require.NoError(t, os.WriteFile(stub, []byte(infoFails), 0o755))
	got, tb = call()
	require.False(t, tb.Failed(), "the success is cached: %s", tb.message())
	assert.Equal(t, "podman", got)

	stubRuntimes(t, map[string]string{"podman": infoFails})
	_, tb = call()
	assert.True(t, tb.Failed(), "another executable on PATH is not answered from the cache")
}
