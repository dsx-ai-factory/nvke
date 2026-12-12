// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cnicommon_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// packagesDir holds the CNI packages, each a Makefile that includes
// cni-common/deb.mk.
var packagesDir = filepath.Join("..", "..")

// runMake runs make in the CNI package dir with args, and returns its combined
// output. deb.mk is GNU make: gmake where it is installed beside an older make,
// as on macOS, else make.
func runMake(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	bin, err := exec.LookPath("gmake")
	if err != nil {
		bin, err = exec.LookPath("make")
		require.NoError(t, err, "make is not on PATH")
	}
	cmd := exec.CommandContext(t.Context(), bin, append([]string{"--no-print-directory", "-C", filepath.Join(packagesDir, dir)}, args...)...)
	// An outer make's flags would carry its variables into this one.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return name == "MAKEFLAGS" || name == "MFLAGS" || name == "GNUMAKEFLAGS" || name == "MAKELEVEL"
	})
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// listing returns the names in dir, sorted.
func listing(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestCleanDebsRemovesOnlyThatPackagesDebs(t *testing.T) {
	// One OUT_DIR shared by every package, as a build writes it: debs of two
	// streams of each CNI, a deb of another package, and the index.
	calico := []string{"nvke-cni-calico-images-3.29.0_1_arm64.deb", "nvke-cni-calico-manifests-3.30.1_1_amd64.deb"}
	ovn := []string{"nvke-cni-ovn-charts-2.4.2_1_amd64.deb", "nvke-cni-ovn-images-2.4.1_1_amd64.deb"}
	others := []string{"Packages", "nvke-kubeadm-distro-1.35.0_1_amd64.deb"}

	tests := []struct {
		cni     string
		removed []string
	}{
		{cni: "cni-calico", removed: calico},
		{cni: "cni-ovn", removed: ovn},
	}
	for _, tt := range tests {
		t.Run(tt.cni, func(t *testing.T) {
			outDir := t.TempDir()
			all := slices.Concat(calico, ovn, others)
			for _, name := range all {
				require.NoError(t, os.WriteFile(filepath.Join(outDir, name), nil, 0o644))
			}

			out, err := runMake(t, tt.cni, "clean-debs", "OUT_DIR="+outDir)
			require.NoError(t, err, out)

			want := slices.DeleteFunc(slices.Clone(all), func(name string) bool { return slices.Contains(tt.removed, name) })
			slices.Sort(want)
			assert.Equal(t, want, listing(t, outDir))
		})
	}
}

func TestCleanDebsRequiresAnAbsoluteOutDir(t *testing.T) {
	tests := []struct {
		name   string
		outDir string
		want   string
	}{
		{name: "empty", outDir: "", want: "OUT_DIR is required, as an absolute path"},
		{name: "relative", outDir: "debs", want: "OUT_DIR must be an absolute path, got 'debs'"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runMake(t, "cni-calico", "clean-debs", "OUT_DIR="+tt.outDir)
			require.Error(t, err)
			assert.Contains(t, out, tt.want)
			assert.NotContains(t, out, "rm -f", "nothing is removed")
		})
	}
}
