// SPDX-FileCopyrightText: Copyright (c) 2026 Yunova Co., Ltd. All rights reserved
// SPDX-License-Identifier: Apache-2.0

package clusters

import (
	"strings"
	"testing"
)

func TestClusterRequestsRejectWrongFieldCase(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
	}{
		{"wrong case only", "controlPlaneKubernetesversion: 1.36.2"},
		{"correct spelling first", "controlPlaneKubernetesVersion: 1.36.1\ncontrolPlaneKubernetesversion: 1.36.2"},
		{"correct spelling last", "controlPlaneKubernetesversion: 1.36.2\ncontrolPlaneKubernetesVersion: 1.36.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, clientFn := newFakeCWE(t, seedCluster("alpha"))
			spec := "name: beta\n" + tc.fields
			_, createErr := run(t, NewCreateCmd(clientFn), "-f", writeSpec(t, spec))
			_, patchErr := run(t, NewPatchCmd(clientFn), "alpha", "--patch", tc.fields)
			const want = `unknown field "controlPlaneKubernetesversion"`
			if createErr == nil || !strings.Contains(createErr.Error(), want) {
				t.Errorf("create error = %v, want %q", createErr, want)
			}
			if patchErr == nil || !strings.Contains(patchErr.Error(), want) {
				t.Errorf("patch error = %v, want %q", patchErr, want)
			}
			if got := fake.seen(); len(got) != 0 {
				t.Errorf("requests = %v, want none", got)
			}
		})
	}
}
