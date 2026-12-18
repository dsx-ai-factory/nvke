// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package containertest is the container tier of the os-image tests: it runs
// the real tools (reprepro, gpg, dpkg-deb, apt) inside Ubuntu containers, so a
// test proves the behaviour of the tools rather than of a fake.
//
// The tier has one switch, NVKE_OS_CONTAINER_RUNTIME. Unset or empty, every
// container test skips. Set to podman or docker, the tests run against that
// runtime, and a runtime that is missing or not working fails them rather than
// skipping them. A container test starts with Runtime.
//
// The harness uses only runtime subcommands and flags that podman and docker
// both accept, and no host networking, so it runs the same under podman on
// macOS and docker on a Linux runner. Containers are started for
// linux/runtime.GOARCH.
//
// Tool images built by ToolImage are tagged localhost/nvke-os-test-tools:<hash>
// and kept for later runs; nothing prunes them. Remove them with
// `podman rmi` (or `docker rmi`) when they are no longer wanted. Binary and
// TestBinary build into a per-process directory under os.TempDir() that stays
// after the process exits, because a package's tests have no exit hook without
// a TestMain.
package containertest

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// EnvRuntime names the environment variable that turns the container tier on.
const EnvRuntime = "NVKE_OS_CONTAINER_RUNTIME"

//go:embed bases/Dockerfile
var baseDockerfile string

// Bases are the digest-pinned Ubuntu images used by the container tests.
var Bases = mustParseBases(baseDockerfile)

func mustParseBases(dockerfile string) []string {
	bases, err := parseBases(dockerfile)
	if err != nil {
		panic(err)
	}
	return bases
}

// parseBases reads the pins-only Dockerfile, not general Dockerfile syntax.
func parseBases(dockerfile string) ([]string, error) {
	var bases []string
	for i, line := range strings.Split(dockerfile, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 4 || fields[0] != "FROM" || fields[2] != "AS" {
			return nil, fmt.Errorf("bases/Dockerfile:%d: want FROM <image:tag@sha256:digest> AS <name>", i+1)
		}
		ref, digest, pinned := strings.Cut(fields[1], "@sha256:")
		_, tag, tagged := strings.Cut(BaseName(ref), ":")
		if !pinned || !tagged || tag == "" || len(digest) != 64 || strings.ToLower(digest) != digest {
			return nil, fmt.Errorf("bases/Dockerfile:%d: image %q must have a tag and SHA-256 digest", i+1, fields[1])
		}
		if _, err := hex.DecodeString(digest); err != nil {
			return nil, fmt.Errorf("bases/Dockerfile:%d: invalid SHA-256 digest: %w", i+1, err)
		}
		bases = append(bases, fields[1])
	}
	if len(bases) == 0 {
		return nil, errors.New("bases/Dockerfile: no image pins")
	}
	return bases, nil
}

// BaseName is base without its registry path or digest, e.g. ubuntu:24.04,
// for use as a subtest name.
func BaseName(base string) string {
	name, _, _ := strings.Cut(base[strings.LastIndex(base, "/")+1:], "@")
	return name
}

// ToolPackages are the Ubuntu packages ToolImage installs on top of a base.
var ToolPackages = []string{"reprepro", "gnupg", "python3", "python3-apt"}

const (
	// modulePath is the module the harness looks for when it walks up from the
	// working directory.
	modulePath = "github.com/dsx-ai-factory/nvke/os-image"
	// infoTimeout bounds `<runtime> info`, so a hung runtime fails the test
	// rather than hanging it.
	infoTimeout = 60 * time.Second
)

// platform is the platform every container runs as.
var platform = "linux/" + goruntime.GOARCH

// verified holds the resolved executable paths whose `info` succeeded. Only a
// success is cached, and by path, so a stub on a test's PATH never answers for
// the real runtime.
var verified sync.Map

// Runtime returns the container runtime named by NVKE_OS_CONTAINER_RUNTIME,
// podman or docker, once `<runtime> info` succeeds. It skips the test when the
// variable is unset or empty, and fails it when the variable holds any other
// value, the runtime is not on PATH, or `info` fails or does not finish in
// time. A second call returns the same value without running `info` again.
func Runtime(t testing.TB) string {
	t.Helper()
	return checkRuntime(t, infoTimeout)
}

func checkRuntime(t testing.TB, timeout time.Duration) string {
	t.Helper()
	name := os.Getenv(EnvRuntime)
	if name == "" {
		t.Skipf("%s is not set: set it to podman or docker to run the container tests", EnvRuntime)
	}
	if name != "podman" && name != "docker" {
		t.Fatalf("%s=%q: want podman or docker", EnvRuntime, name)
	}
	exe, err := exec.LookPath(name)
	if err == nil {
		exe, err = filepath.Abs(exe)
	}
	if err != nil {
		t.Fatalf("%s=%q: %v", EnvRuntime, name, err)
	}
	if _, ok := verified.Load(exe); ok {
		return name
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, exe, "info")
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("did not finish within %s: %w", timeout, ctx.Err())
		}
		t.Fatalf("%s=%q: %s info: %v\n%s", EnvRuntime, name, exe, err, stderr.String())
	}
	verified.Store(exe, struct{}{})
	return name
}

// runtimeCmd runs the runtime with args and returns its stdout, failing the
// test with both output streams when it exits non-zero.
func runtimeCmd(t testing.TB, rt string, args ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(rt, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s %q: %v\nstdout:\n%s\nstderr:\n%s", rt, args, err, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// randomHex returns n random bytes as hex, for names that must not collide.
func randomHex(t testing.TB, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("reading random bytes: %v", err)
	}
	return hex.EncodeToString(b)
}

// moduleRoot walks up from the working directory to the os-image module root.
func moduleRoot() (string, error) {
	start, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("finding the %s module root: %w", modulePath, err)
	}
	for dir := start; ; dir = filepath.Dir(dir) {
		f, err := os.Open(filepath.Join(dir, "go.mod"))
		if err == nil {
			mod := moduleLine(f)
			_ = f.Close()
			if mod == modulePath {
				return dir, nil
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("finding the %s module root: %w", modulePath, err)
		}
		if filepath.Dir(dir) == dir {
			return "", fmt.Errorf("no go.mod for module %s at or above %s", modulePath, start)
		}
	}
}

// moduleLine returns the module path a go.mod declares.
func moduleLine(f *os.File) string {
	s := bufio.NewScanner(f)
	for s.Scan() {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(s.Text()), "module "); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`)
		}
	}
	return ""
}

func mustModuleRoot(t testing.TB) string {
	t.Helper()
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	return root
}
