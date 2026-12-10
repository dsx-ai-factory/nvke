// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package containertest

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	nvkeOS      = "github.com/dsx-ai-factory/nvke/os-image/cmd/nvke-os"
	nvkeOSNode  = "github.com/dsx-ai-factory/nvke/os-image/cmd/nvke-os-node"
	thisPackage = "github.com/dsx-ai-factory/nvke/os-image/internal/containertest"
)

// TestBinaries is a container-tier test because Binary and TestBinary write
// outside t.TempDir().
func TestBinaries(t *testing.T) {
	rt := Runtime(t)
	t.Parallel()
	type result struct {
		path string
		info os.FileInfo
	}
	var mu sync.Mutex
	results := map[string][]result{}
	record := func(t *testing.T, key, path string) {
		info, err := os.Stat(path)
		require.NoError(t, err)
		mu.Lock()
		defer mu.Unlock()
		results[key] = append(results[key], result{path, info})
	}

	// The bases run in parallel, so their calls are concurrent first calls.
	passed := t.Run("bases", func(t *testing.T) {
		eachBase(t, rt, func(t *testing.T, rt, base string) {
			bin := Binary(t, nvkeOS)
			test := TestBinary(t, thisPackage)
			record(t, "bin", bin)
			record(t, "test", test)

			c := toolContainer(t, rt, base)
			c.CopyIn(t, bin, "/usr/local/bin/nvke-os")
			c.CopyIn(t, test, "/usr/local/bin/containertest.test")
			r := c.Exec(t, "/usr/local/bin/nvke-os", "--version")
			assert.Equal(t, 0, r.Code, "nvke-os --version: %s", r.Stderr)
			listed := c.MustExec(t, "/usr/local/bin/containertest.test", "-test.list", ".")
			assert.Contains(t, strings.Fields(listed), "TestBuildDeb")
		})
	})
	if !passed {
		return
	}

	bin, test := Binary(t, nvkeOS), TestBinary(t, thisPackage)
	record(t, "bin", bin)
	record(t, "test", test)
	for key, rs := range results {
		for _, r := range rs[1:] {
			assert.Equal(t, rs[0].path, r.path, "%s: every call returns the same path", key)
			assert.True(t, os.SameFile(rs[0].info, r.info), "%s: the same file", key)
			assert.Equal(t, rs[0].info.ModTime(), r.info.ModTime(), "%s: not rebuilt", key)
		}
	}

	node := Binary(t, nvkeOSNode)
	assert.NotEqual(t, bin, node, "distinct import paths never share a file")
	assert.NotEqual(t, bin, test)

	for _, p := range []string{bin, test, node} {
		out, err := exec.Command("go", "version", "-m", p).CombinedOutput()
		require.NoError(t, err, "go version -m %s: %s", p, out)
		settings := map[string]string{}
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) == 2 && f[0] == "build" {
				if k, v, ok := strings.Cut(f[1], "="); ok {
					settings[k] = v
				}
			}
		}
		assert.Equal(t, "0", settings["CGO_ENABLED"], "%s", p)
		assert.Equal(t, "linux", settings["GOOS"], "%s", p)
		assert.Equal(t, runtime.GOARCH, settings["GOARCH"], "%s", p)
	}
}
