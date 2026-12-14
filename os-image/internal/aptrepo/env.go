// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package aptrepo

import (
	"os"
	"slices"
	"strings"
)

// toolEnv is the environment of every reprepro and gpg call: the process
// environment without SOURCE_DATE_EPOCH, with each NAME=value of set in place
// of any variable of that name. A build shell may export SOURCE_DATE_EPOCH
// (the macOS stock builder's devShell sets 315532800), but the Release file's
// Date and the signing key's creation time must come from the clock, so it is
// dropped as bundle-lib.sh's podman build drops it with env -u. The result is
// never nil, so runner.Cmd never falls back to the process environment.
func toolEnv(set ...string) []string {
	drop := []string{"SOURCE_DATE_EPOCH"}
	for _, kv := range set {
		name, _, _ := strings.Cut(kv, "=")
		drop = append(drop, name)
	}
	env := []string{}
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); !slices.Contains(drop, name) {
			env = append(env, kv)
		}
	}
	return append(env, set...)
}
