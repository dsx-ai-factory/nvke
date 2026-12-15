// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package migrations

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestUnit_BackfillMachinePreTerminateHooksRequiresOwnership(t *testing.T) {
	nodeID := uuid.New()
	tests := map[string]struct {
		annotations map[string]string
		adopted     bool
		wantHook    bool
	}{
		"owned Machine":         {annotations: map[string]string{keys.MachineHostID.String(): nodeID.String()}, wantHook: true},
		"legacy ownership":      {annotations: map[string]string{keys.MachineHostID.Legacy(): nodeID.String()}, wantHook: true},
		"same-name replacement": {annotations: map[string]string{keys.MachineHostID.String(): uuid.NewString()}},
		"no ownership marker":   {},
		"adopted node":          {annotations: map[string]string{keys.MachineHostID.String(): nodeID.String()}, adopted: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			node := db.Node{ID: nodeID, Name: "worker"}
			if test.adopted {
				node.Conditions.Adopted = db.NewCondition(true, "adopted")
			}
			database := &testutil.MockDB{}
			database.On("ListNodes", mock.Anything, db.NodeFilters{}).Return([]db.Node{node}, nil).Once()
			machine := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{
				Name: node.Name, Namespace: constants.NamespaceNVKESystem, Annotations: test.annotations,
			}}
			scheme := runtime.NewScheme()
			require.NoError(t, clusterv1.AddToScheme(scheme))
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine).Build()

			require.NoError(t, BackfillMachinePreTerminateHooks(t.Context(), database, k8sClient, machine.Namespace))
			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(machine), machine))
			_, hasHook := machine.Annotations[constants.NVKEPreTerminateHook]
			require.Equal(t, test.wantHook, hasHook)
			database.AssertExpectations(t)
		})
	}
}
