// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package containertest

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	goruntime "runtime"
	"sync"
	"testing"
)

// built is the per-process build directory and one entry per output file.
var built struct {
	dirOnce sync.Once
	dir     string
	dirErr  error

	mu    sync.Mutex
	files map[string]*goBuild
}

// goBuild is one output file. Its mutex makes a concurrent caller wait for the
// build in progress rather than start a second one.
type goBuild struct {
	mu   sync.Mutex
	done bool
}

// Binary builds the main package importPath for linux/GOARCH with
// CGO_ENABLED=0, using the go on PATH inside the os-image module, and returns
// the binary's host path. Later calls in the process, concurrent ones included,
// return the same file without rebuilding it.
func Binary(t testing.TB, importPath string) string {
	t.Helper()
	return buildGo(t, false, importPath)
}

// TestBinary is Binary for the tests of importPath: it builds them with
// `go test -c`.
func TestBinary(t testing.TB, importPath string) string {
	t.Helper()
	return buildGo(t, true, importPath)
}

func buildGo(t testing.TB, test bool, importPath string) string {
	t.Helper()
	built.dirOnce.Do(func() {
		built.dir, built.dirErr = os.MkdirTemp("", "nvke-os-containertest-")
	})
	if built.dirErr != nil {
		t.Fatalf("making the build directory: %v", built.dirErr)
	}
	kind, args := "bin", []string{"build"}
	if test {
		kind, args = "test", []string{"test", "-c"}
	}
	sum := sha256.Sum256([]byte(kind + " " + importPath))
	out := filepath.Join(built.dir, path.Base(importPath)+"-"+kind+"-"+hex.EncodeToString(sum[:])[:12])

	built.mu.Lock()
	if built.files == nil {
		built.files = map[string]*goBuild{}
	}
	b, ok := built.files[out]
	if !ok {
		b = &goBuild{}
		built.files[out] = b
	}
	built.mu.Unlock()

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.done {
		return out
	}
	cmd := exec.Command("go", append(args, "-o", out, importPath)...)
	cmd.Dir = mustModuleRoot(t)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+goruntime.GOARCH)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go %q: %v\n%s", cmd.Args[1:], err, output)
	}
	b.done = true
	return out
}
