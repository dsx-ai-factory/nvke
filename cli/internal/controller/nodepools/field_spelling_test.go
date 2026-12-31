// SPDX-FileCopyrightText: Copyright (c) 2026 Yunova Co., Ltd. All rights reserved
// SPDX-License-Identifier: Apache-2.0

package nodepools

import (
	"strings"
	"testing"
)

func TestNodePoolRequestsRejectWrongFieldCase(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
	}{
		{"wrong case only", "desiredNodecount: 4"},
		{"correct spelling first", "desiredNodeCount: 1\ndesiredNodecount: 4"},
		{"correct spelling last", "desiredNodecount: 4\ndesiredNodeCount: 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake, clientFn := newFakeCWE(t, seed{clusterName: "alpha", name: "workers", desiredNodeCount: 1})
			spec := "clusterID: " + fake.clusterIDFor(t, "alpha").String() + "\nname: extra-workers\nnodeNamePrefix: xw\n" + tc.fields
			create := NewCreateCmd(clientFn)
			create.SetIn(strings.NewReader(spec))
			_, createErr := run(t, create, "-f", "-")
			_, patchErr := run(t, NewPatchCmd(clientFn), "workers", "--cluster", "alpha", "--patch", tc.fields)
			const want = `unknown field "desiredNodecount"`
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
