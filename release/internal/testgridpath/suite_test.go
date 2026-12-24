// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package testgridpath

import "testing"

func TestSlug(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"NVKE E2E Suite", "nvke-e2e-suite"},
		{"nvke-e2e-suite", "nvke-e2e-suite"},
		{"  NVKE   E2E  Suite  ", "nvke-e2e-suite"},
		{"NVKE_E2E.Suite!", "nvke-e2e-suite"},
		{"", ""},
	} {
		if got := SuiteSlug(tc.in); got != tc.want {
			t.Errorf("SuiteSlug(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
