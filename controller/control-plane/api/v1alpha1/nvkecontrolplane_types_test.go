// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"testing"

	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestSchemeRegistersNVKEControlPlane(t *testing.T) {
	t.Parallel()

	scheme := k8sruntime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	gvk := schema.GroupVersionKind{Group: GroupName, Version: "v1alpha1", Kind: "NVKEControlPlane"}
	if !scheme.Recognizes(gvk) {
		t.Fatalf("scheme does not recognize %s", gvk)
	}
}
