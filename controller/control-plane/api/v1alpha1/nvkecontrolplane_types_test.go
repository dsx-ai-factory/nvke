// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	structuraldefaulting "k8s.io/apiextensions-apiserver/pkg/apiserver/schema/defaulting"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/yaml"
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

func TestSpecJSONRoundTrip(t *testing.T) {
	t.Parallel()

	t.Run("empty object decodes", func(t *testing.T) {
		t.Parallel()
		var cp NVKEControlPlane
		require.NoError(t, json.Unmarshal([]byte(`{}`), &cp))
		out, err := json.Marshal(cp)
		require.NoError(t, err)
		assert.JSONEq(t, `{"metadata":{},"spec":{},"status":{}}`, string(out))
	})

	t.Run("template ref survives decode, copy and encode", func(t *testing.T) {
		t.Parallel()
		in := `{"spec":{"replicas":3,"version":"v1.36.1","machineTemplate":{"spec":{"infrastructureRef":` +
			`{"apiGroup":"infrastructure.cluster.x-k8s.io","kind":"NicoMachineTemplate","name":"cp"}}}}}`
		var cp NVKEControlPlane
		require.NoError(t, json.Unmarshal([]byte(in), &cp))
		out, err := json.Marshal(cp.DeepCopy())
		require.NoError(t, err)
		assert.JSONEq(t, `{"replicas":3,"version":"v1.36.1","machineTemplate":{"spec":{"infrastructureRef":`+
			`{"apiGroup":"infrastructure.cluster.x-k8s.io","kind":"NicoMachineTemplate","name":"cp"}}}}`, specJSON(t, out))
	})

	t.Run("typed create omits empty optional objects", func(t *testing.T) {
		t.Parallel()
		cp := NVKEControlPlane{Spec: NVKEControlPlaneSpec{Version: "v1.36.1"}}
		out, err := json.Marshal(cp)
		require.NoError(t, err)
		spec := specJSON(t, out)
		assert.NotContains(t, spec, `"controlPlaneEndpoint"`)
		assert.NotContains(t, spec, `"lifecycle"`)
		assert.NotContains(t, spec, `"metadata"`)
	})

	t.Run("allocated empty template metadata maps are omitted", func(t *testing.T) {
		t.Parallel()
		for name, meta := range map[string]NVKEControlPlaneTemplateMetadata{
			"labels":      {Labels: map[string]string{}},
			"annotations": {Annotations: map[string]string{}},
		} {
			cp := NVKEControlPlane{Spec: NVKEControlPlaneSpec{Version: "v1.36.1", MachineTemplate: NVKEControlPlaneMachineTemplate{ObjectMeta: meta}}}
			out, err := json.Marshal(cp)
			require.NoError(t, err, name)
			assert.NotContains(t, specJSON(t, out), `"metadata"`, name)
		}
	})

	t.Run("nonempty template metadata is kept", func(t *testing.T) {
		t.Parallel()
		meta := NVKEControlPlaneTemplateMetadata{Labels: map[string]string{"pool": "control-plane"}}
		out, err := json.Marshal(NVKEControlPlaneMachineTemplate{ObjectMeta: meta})
		require.NoError(t, err)
		assert.Contains(t, string(out), `"metadata":{"labels":{"pool":"control-plane"}}`)
	})

	t.Run("explicit zero replicas is kept", func(t *testing.T) {
		t.Parallel()
		out, err := json.Marshal(NVKEControlPlaneSpec{Replicas: ptr.To[int32](0)})
		require.NoError(t, err)
		assert.Contains(t, string(out), `"replicas":0`)
	})

	t.Run("explicit false externalManagedControlPlane is kept", func(t *testing.T) {
		t.Parallel()
		out, err := json.Marshal(NVKEControlPlaneStatus{ExternalManagedControlPlane: ptr.To(false)})
		require.NoError(t, err)
		assert.Contains(t, string(out), `"externalManagedControlPlane":false`)
	})
}

func specJSON(t *testing.T, obj []byte) string {
	t.Helper()
	var m struct {
		Spec json.RawMessage `json:"spec"`
	}
	require.NoError(t, json.Unmarshal(obj, &m))
	return string(m.Spec)
}

func loadCRDSchema(t *testing.T) (*apiextensions.CustomResourceDefinition, *structuralschema.Structural) {
	t.Helper()
	raw, err := os.ReadFile("../../config/crd/bases/controlplane.cluster.x-k8s.io_nvkecontrolplanes.yaml")
	require.NoError(t, err)
	var v1crd apiextensionsv1.CustomResourceDefinition
	require.NoError(t, yaml.UnmarshalStrict(raw, &v1crd))
	var crd apiextensions.CustomResourceDefinition
	require.NoError(t, apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&v1crd, &crd, nil))
	// The internal type hoists a schema that is identical across versions to spec.
	require.NotNil(t, crd.Spec.Validation)
	ss, err := structuralschema.NewStructural(crd.Spec.Validation.OpenAPIV3Schema)
	require.NoError(t, err)
	return &crd, ss
}

func TestCRDDefaults(t *testing.T) {
	t.Parallel()
	_, ss := loadCRDSchema(t)

	minimal := func() map[string]any {
		return map[string]any{"spec": map[string]any{"version": "v1.36.1"}}
	}

	t.Run("omitted lifecycle and replicas are defaulted", func(t *testing.T) {
		t.Parallel()
		obj := minimal()
		structuraldefaulting.Default(obj, ss)
		spec := obj["spec"].(map[string]any)
		assert.EqualValues(t, 3, spec["replicas"])
		assert.Equal(t, map[string]any{"provisioning": map[string]any{"maxInFlight": int64(1)}}, spec["lifecycle"])
	})

	t.Run("empty lifecycle gets maxInFlight", func(t *testing.T) {
		t.Parallel()
		obj := minimal()
		obj["spec"].(map[string]any)["lifecycle"] = map[string]any{"provisioning": map[string]any{}}
		structuraldefaulting.Default(obj, ss)
		lc := obj["spec"].(map[string]any)["lifecycle"].(map[string]any)
		assert.Equal(t, map[string]any{"maxInFlight": int64(1)}, lc["provisioning"])
	})

	t.Run("explicit values are preserved", func(t *testing.T) {
		t.Parallel()
		obj := minimal()
		spec := obj["spec"].(map[string]any)
		spec["replicas"] = int64(0)
		spec["lifecycle"] = map[string]any{"provisioning": map[string]any{"maxInFlight": int64(2)}}
		structuraldefaulting.Default(obj, ss)
		assert.EqualValues(t, 0, spec["replicas"])
		assert.Equal(t, map[string]any{"maxInFlight": int64(2)}, spec["lifecycle"].(map[string]any)["provisioning"])
	})
}

func TestCRDScaleSubresource(t *testing.T) {
	t.Parallel()
	crd, _ := loadCRDSchema(t)

	require.NotNil(t, crd.Spec.Subresources)
	scale := crd.Spec.Subresources.Scale
	require.NotNil(t, scale)
	assert.Equal(t, ".spec.replicas", scale.SpecReplicasPath)
	assert.Equal(t, ".status.replicas", scale.StatusReplicasPath)
	require.NotNil(t, scale.LabelSelectorPath)
	assert.Equal(t, ".status.selector", *scale.LabelSelectorPath)
}
