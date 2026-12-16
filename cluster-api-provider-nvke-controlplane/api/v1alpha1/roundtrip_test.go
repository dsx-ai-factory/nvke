// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
)

func TestOptionalStructsOmitZero(t *testing.T) {
	t.Parallel()

	t.Run("empty machineTemplate metadata is omitted", func(t *testing.T) {
		t.Parallel()
		mt := NVKEControlPlaneMachineTemplate{
			Spec: NVKEControlPlaneMachineTemplateSpec{
				InfrastructureRef: clusterv1.ContractVersionedObjectReference{
					Kind: "ProvisionedMachineTemplate",
					Name: "cp",
				},
			},
		}
		obj := marshalObject(t, mt)
		_, ok := obj["metadata"]
		require.False(t, ok, "zero metadata must not encode as {}")
	})

	t.Run("empty controlPlaneEndpoint is omitted", func(t *testing.T) {
		t.Parallel()
		obj := marshalObject(t, NVKEControlPlaneSpec{Version: "v1.34.0"})
		_, ok := obj["controlPlaneEndpoint"]
		require.False(t, ok, "zero controlPlaneEndpoint must not encode as {}")
	})

	t.Run("set machineTemplate metadata is kept", func(t *testing.T) {
		t.Parallel()
		mt := NVKEControlPlaneMachineTemplate{
			ObjectMeta: clusterv1.ObjectMeta{Labels: map[string]string{"role": "control-plane"}},
		}
		obj := marshalObject(t, mt)
		require.Contains(t, obj, "metadata")
	})

	t.Run("set controlPlaneEndpoint is kept", func(t *testing.T) {
		t.Parallel()
		obj := marshalObject(t, NVKEControlPlaneSpec{
			ControlPlaneEndpoint: clusterv1.APIEndpoint{Host: "api.example.invalid", Port: 6443},
		})
		require.Contains(t, obj, "controlPlaneEndpoint")
	})
}

func TestNativeComponentConfigRoundTrip(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		dest  any
		in    string
		extra string
	}{
		{
			name:  "authenticationConfig keeps jwt",
			dest:  &KubernetesAPIServer{},
			in:    `{"authenticationConfig":{"apiVersion":"apiserver.config.k8s.io/v1","kind":"AuthenticationConfiguration","jwt":[{"issuer":{"url":"https://example.invalid"}}]}}`,
			extra: `"jwt"`,
		},
		{
			name:  "kubelet configuration keeps maxPods",
			dest:  &Kubelet{},
			in:    `{"configuration":{"apiVersion":"kubelet.config.k8s.io/v1beta1","kind":"KubeletConfiguration","maxPods":110}}`,
			extra: `"maxPods"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require.NoError(t, json.Unmarshal([]byte(tc.in), tc.dest))
			out, err := json.Marshal(tc.dest)
			require.NoError(t, err)
			require.Contains(t, string(out), tc.extra)
		})
	}
}

func marshalObject(t *testing.T, v any) map[string]json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	var obj map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(b, &obj))
	return obj
}
