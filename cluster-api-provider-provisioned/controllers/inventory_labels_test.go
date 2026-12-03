// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package controllers holds the reconcilers of the provisioned Cluster API
// infrastructure provider.
//
// The package imports nothing from the cloud-workflow-engine. Everything it
// needs comes from the Kubernetes API, from Cluster API, and from the sibling
// api/v1alpha1 package, so the provider can move to its own module or
// repository without a code change.
package controllers

import "testing"

func TestLabelsMatchRequiresPresentKey(t *testing.T) {
	tests := []struct {
		name     string
		host     map[string]string
		selector map[string]string
		want     bool
	}{
		{"missing key, empty value wanted", map[string]string{"role": "worker"}, map[string]string{"node-role.kubernetes.io/control-plane": ""}, false},
		{"nil labels, empty value wanted", nil, map[string]string{"k": ""}, false},
		{"present key, empty value wanted", map[string]string{"k": ""}, map[string]string{"k": ""}, true},
		{"present key, same value", map[string]string{"k": "a"}, map[string]string{"k": "a"}, true},
		{"present key, different value", map[string]string{"k": "a"}, map[string]string{"k": "b"}, false},
		{"empty selector matches all", map[string]string{"k": "a"}, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := labelsMatch(tc.host, tc.selector); got != tc.want {
				t.Errorf("labelsMatch(%v, %v) = %v, want %v", tc.host, tc.selector, got, tc.want)
			}
		})
	}
}
