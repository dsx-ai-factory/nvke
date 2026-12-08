// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestArtifactMakeTargetInputs checks the Make target's required inputs and
// path handling, with the inputs in its environment as callers pass them.
func TestArtifactMakeTargetInputs(t *testing.T) {
	// The recipe joins the shell's physical working directory, so a checkout
	// reached through a symlink resolves to its target.
	cliDir, err := filepath.Abs("../..")
	if err == nil {
		cliDir, err = filepath.EvalSymlinks(cliDir)
	}
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe.sh")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\nprintf '%s\\n' \"$NVKECTL_ARTIFACT\" \"$NVKECTL_ARTIFACT_VERSION\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		binary  string
		version string
		wantErr bool
	}{
		{name: "absolute spaced path", binary: filepath.Join(dir, "space path", "nvkectl"), version: "v1"},
		{name: "relative spaced path", binary: "space path/nvkectl", version: "v1"},
		{name: "relative path", binary: "bin/nvkectl", version: "v1"},
		{name: "absolute backtick path", binary: filepath.Join(dir, "`printf changed`", "nvkectl"), version: "v1"},
		{name: "relative backtick path", binary: "`printf changed`/nvkectl", version: "v1"},
		{name: "dollar path", binary: filepath.Join(dir, "a$b", "nvkectl"), version: "v1"},
		{name: "backtick version", binary: "bin/nvkectl", version: "v1`printf changed`"},
		{name: "missing artifact", version: "v1", wantErr: true},
		{name: "missing version", binary: "space path/nvkectl", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command("make", "--no-print-directory", "-C", "../..", "test-artifact", "GO="+probe)
			cmd.Env = artifactEnv(tc.binary, tc.version)
			output, err := cmd.CombinedOutput()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected required-input rejection, got %s", output)
				}
				return
			}
			if err != nil {
				t.Fatalf("make test-artifact: %v\n%s", err, output)
			}
			wantBinary := tc.binary
			if !filepath.IsAbs(wantBinary) {
				wantBinary = filepath.Join(cliDir, wantBinary)
			}
			if !strings.HasSuffix(string(output), wantBinary+"\n"+tc.version+"\n") {
				t.Fatalf("expected binary %q and version %q, got: %s", wantBinary, tc.version, output)
			}
		})
	}
}

// artifactEnv is this process's environment with the target's inputs set to
// binary and version, or removed when empty.
func artifactEnv(binary, version string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "NVKECTL_ARTIFACT=") && !strings.HasPrefix(kv, "NVKECTL_ARTIFACT_VERSION=") {
			env = append(env, kv)
		}
	}
	if binary != "" {
		env = append(env, "NVKECTL_ARTIFACT="+binary)
	}
	if version != "" {
		env = append(env, "NVKECTL_ARTIFACT_VERSION="+version)
	}
	return env
}

// TestArtifactContractFileCompilesAlone checks what test-artifact compiles:
// contract_test.go on its own, which breaks if it uses a helper from another
// file of this package. The Make-target test above replaces go with a probe.
func TestArtifactContractFileCompilesAlone(t *testing.T) {
	cmd := exec.Command("go", "vet", "./contract_test.go")
	cmd.Env = artifactEnv("", "")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go vet ./contract_test.go: %v\n%s", err, output)
	}
}
