// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import "testing"

func TestUpgradeHops(t *testing.T) {
	for _, tc := range []struct {
		env  string
		want int
	}{
		{"", len(upgradeKubernetesVersionChain)},
		{"1", 1},
		{"2", len(upgradeKubernetesVersionChain)},
		{"9", len(upgradeKubernetesVersionChain)},
		{"0", len(upgradeKubernetesVersionChain)},
		{"x", len(upgradeKubernetesVersionChain)},
	} {
		t.Setenv("NKE_E2E_UPGRADE_HOPS", tc.env)
		if got := upgradeHops(); len(got) != tc.want || got[0] != upgradeKubernetesVersionChain[0] {
			t.Errorf("NKE_E2E_UPGRADE_HOPS=%q: got %v, want the first %d of %v", tc.env, got, tc.want, upgradeKubernetesVersionChain)
		}
	}
}

func TestUpgradeTargets(t *testing.T) {
	t.Setenv("NKE_E2E_UPGRADE_HOPS", "")
	if got := upgradeTargets(""); len(got) != len(upgradeKubernetesVersionChain) || got[0] != upgradeKubernetesVersionChain[0] {
		t.Errorf("an entry that names no version: got %v, want the chain %v", got, upgradeKubernetesVersionChain)
	}
	// The cap of the chain is not for an entry that names its own version.
	t.Setenv("NKE_E2E_UPGRADE_HOPS", "1")
	if got := upgradeTargets("1.37.0"); len(got) != 1 || got[0] != "1.37.0" {
		t.Errorf("an entry that names 1.37.0: got %v, want that version alone", got)
	}
}
