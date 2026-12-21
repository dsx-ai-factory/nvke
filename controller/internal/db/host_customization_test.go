// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestControlPlaneConfigSpecEqual_HostCustomization(t *testing.T) {
	step := func(files []HostCustomizationFile, commands ...string) ControlPlaneConfigSpec {
		return ControlPlaneConfigSpec{HostCustomization: &HostCustomization{PreBootstrap: &HostCustomizationStep{Files: files, Commands: commands}}}
	}
	file := HostCustomizationFile{Path: "/etc/motd", Content: "hi", Owner: "root:root", Permissions: "0644"}

	tests := map[string]struct {
		a, b ControlPlaneConfigSpec
		want bool
	}{
		"nothing equals nothing": {
			a:    ControlPlaneConfigSpec{},
			b:    ControlPlaneConfigSpec{},
			want: true,
		},
		"an empty step equals nothing": {
			a:    step(nil),
			b:    ControlPlaneConfigSpec{},
			want: true,
		},
		"an empty host customization equals nothing": {
			a:    ControlPlaneConfigSpec{HostCustomization: &HostCustomization{}},
			b:    ControlPlaneConfigSpec{},
			want: true,
		},
		"the same files and commands": {
			a:    step([]HostCustomizationFile{file}, "echo hi"),
			b:    step([]HostCustomizationFile{file}, "echo hi"),
			want: true,
		},
		"a changed command": {
			a: step(nil, "echo hi"),
			b: step(nil, "echo bye"),
		},
		"a changed file": {
			a: step([]HostCustomizationFile{file}),
			b: step([]HostCustomizationFile{{Path: "/etc/motd", Content: "bye"}}),
		},
		"a step against nothing": {
			a: step(nil, "echo hi"),
			b: ControlPlaneConfigSpec{},
		},
		"command order matters": {
			a: step(nil, "a", "b"),
			b: step(nil, "b", "a"),
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tt.want, tt.a.Equal(tt.b))
		})
	}
}
