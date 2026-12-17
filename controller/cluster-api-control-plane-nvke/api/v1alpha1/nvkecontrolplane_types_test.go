// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

func TestEmptySpecJSONIsEmptyObject(t *testing.T) {
	t.Parallel()

	raw, err := json.Marshal(NVKEControlPlaneSpec{})
	if err != nil {
		t.Fatalf("marshal empty spec: %v", err)
	}
	if string(raw) != "{}" {
		t.Fatalf("empty spec must JSON-encode as {}, got %s", raw)
	}
}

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

// TestGeneratedCRDDocumentsEmptySpec is the testable unit for this scaffold:
// controller-gen must emit a namespaced NVKEControlPlane CRD whose spec schema
// has no properties. A feature PR that adds a spec field is expected to fail
// this test until the assertion is updated.
func TestGeneratedCRDDocumentsEmptySpec(t *testing.T) {
	t.Parallel()

	crdPath := filepath.Join("..", "..", "config", "crd", "bases", "controlplane.cluster.x-k8s.io_nvkecontrolplanes.yaml")
	raw, err := os.ReadFile(crdPath)
	if err != nil {
		t.Fatalf("read generated CRD %s: %v", crdPath, err)
	}

	decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(raw), 4096)
	obj := &unstructured.Unstructured{}
	for {
		if err := decoder.Decode(obj); err != nil {
			if errors.Is(err, io.EOF) {
				t.Fatal("generated CRD YAML has no CustomResourceDefinition document")
			}
			t.Fatalf("decode generated CRD: %v", err)
		}
		if obj.GetKind() == "CustomResourceDefinition" {
			break
		}
		obj = &unstructured.Unstructured{}
	}

	if got, want := obj.GetName(), "nvkecontrolplanes.controlplane.cluster.x-k8s.io"; got != want {
		t.Fatalf("CRD name: got %q, want %q", got, want)
	}

	group, _, err := unstructured.NestedString(obj.Object, "spec", "group")
	if err != nil {
		t.Fatalf("spec.group: %v", err)
	}
	if group != GroupName {
		t.Fatalf("spec.group: got %q, want %q", group, GroupName)
	}

	kind, _, err := unstructured.NestedString(obj.Object, "spec", "names", "kind")
	if err != nil {
		t.Fatalf("spec.names.kind: %v", err)
	}
	if kind != "NVKEControlPlane" {
		t.Fatalf("spec.names.kind: got %q, want NVKEControlPlane", kind)
	}

	scope, _, err := unstructured.NestedString(obj.Object, "spec", "scope")
	if err != nil {
		t.Fatalf("spec.scope: %v", err)
	}
	if scope != "Namespaced" {
		t.Fatalf("spec.scope: got %q, want Namespaced", scope)
	}

	versions, found, err := unstructured.NestedSlice(obj.Object, "spec", "versions")
	if err != nil {
		t.Fatalf("spec.versions: %v", err)
	}
	if !found || len(versions) == 0 {
		t.Fatal("spec.versions is empty")
	}
	v0, ok := versions[0].(map[string]any)
	if !ok {
		t.Fatalf("spec.versions[0] is %T, want map", versions[0])
	}
	specSchema, found, err := unstructured.NestedMap(v0, "schema", "openAPIV3Schema", "properties", "spec")
	if err != nil {
		t.Fatalf("spec OpenAPI schema: %v", err)
	}
	if !found {
		t.Fatal("CRD is missing spec in the OpenAPI schema")
	}
	props, hasProps := specSchema["properties"]
	if !hasProps {
		return
	}
	propMap, ok := props.(map[string]any)
	if !ok {
		t.Fatalf("spec.properties is %T, want map", props)
	}
	if len(propMap) > 0 {
		keys := make([]string, 0, len(propMap))
		for k := range propMap {
			keys = append(keys, k)
		}
		t.Fatalf("empty-CRD scaffold forbids spec properties, found %v", keys)
	}
}
