// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package release_test

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/os-image/internal/release"
)

func TestRoots(t *testing.T) {
	spec, err := release.Load(filepath.Join("..", "..", "release", "26.04.yaml"))
	require.NoError(t, err)
	tests := []struct {
		name, layout string
		want         []string
		wantErr      string
	}{
		{name: "lvm adds nothing: the base names the boot packages", layout: "lvm"},
		{
			name: "lvm-luks: the layout's depends", layout: "lvm-luks",
			want: []string{"cryptsetup", "cryptsetup-initramfs", "initramfs-tools", "clevis", "clevis-luks", "clevis-tpm2", "clevis-initramfs"},
		},
		{name: "unknown layout", layout: "zfs", wantErr: `no layout "zfs"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := release.Roots(spec, tt.layout)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func TestRootsDropsConstraintsAndRejectsAlternatives(t *testing.T) {
	spec, err := release.Load(filepath.Join("..", "..", "release", "26.04.yaml"))
	require.NoError(t, err)
	spec.Spec.Layouts = []release.Layout{{Name: "x", Depends: []string{"erofs-utils (>= 1.8.2)", "erofs-utils"}}}
	got, err := release.Roots(spec, "x")
	require.NoError(t, err)
	require.Equal(t, []string{"erofs-utils"}, got, "a name is listed once, without its constraint")

	spec.Spec.Layouts[0].Depends = []string{"a | b"}
	_, err = release.Roots(spec, "x")
	require.ErrorContains(t, err, "alternative")
}
