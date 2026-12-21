// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package temporal

import (
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/converter"

	rollouttemporal "github.com/dsx-ai-factory/nvke/controller/internal/rollout/temporal"
	"github.com/dsx-ai-factory/nvke/controller/internal/temporal/activities"
)

func TestUnit_NodeProvisioningContextDecodesRecordedResult(t *testing.T) {
	payload := &commonpb.Payload{
		Metadata: map[string][]byte{converter.MetadataEncoding: []byte(converter.MetadataEncodingJSON)},
		Data: []byte(`{
			"NodeID": "60000000-0000-0000-0000-000000000002",
			"ConfigProfile": "legacy-profile",
			"ManagedByNodePool": true,
			"NodeAgentVersion": "v0.1.2",
			"NodeAgentUpdateMethod": "apt",
			"ControlPlane": true
		}`),
	}

	var result activities.NodeProvisioningContext
	require.NoError(t, NewDataConverter().FromPayload(payload, &result))
	require.Equal(t, activities.NodeProvisioningContext{
		NodeID:                uuid.MustParse("60000000-0000-0000-0000-000000000002"),
		ManagedByNodePool:     true,
		NodeAgentVersion:      "v0.1.2",
		NodeAgentUpdateMethod: "apt",
		ControlPlane:          true,
	}, result)
}

func TestLegacyAndRolloutActivityMethodNamesDoNotCollide(t *testing.T) {
	legacyType := reflect.TypeOf((*activities.Activities)(nil))
	rolloutType := reflect.TypeOf((*rollouttemporal.Activities)(nil))

	legacyNames := make(map[string]struct{}, legacyType.NumMethod())
	for i := range legacyType.NumMethod() {
		legacyNames[legacyType.Method(i).Name] = struct{}{}
	}

	for i := range rolloutType.NumMethod() {
		name := rolloutType.Method(i).Name
		_, collides := legacyNames[name]
		require.Falsef(t, collides,
			"activity method %q exists on both legacy and rollout activity receivers; Temporal may resolve a function-based legacy invocation to the rollout activity name", name)
	}
}
