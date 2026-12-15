// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

func TestControlPlaneConfigDiff_HostCustomization(t *testing.T) {
	spec := func(paths []string, commands ...string) *db.ControlPlaneConfigSpec {
		step := &db.HostCustomizationStep{Commands: commands}
		for _, path := range paths {
			step.Files = append(step.Files, db.HostCustomizationFile{Path: path, Content: "s3cret", Owner: "root:root", Permissions: "0600"})
		}
		return &db.ControlPlaneConfigSpec{HostCustomization: &db.HostCustomization{PreBootstrap: step}}
	}

	tests := map[string]struct {
		prev, curr *db.ControlPlaneConfigSpec
		want       []api.ControlPlaneConfigField
	}{
		"unchanged records nothing": {
			prev: spec([]string{"/etc/a"}, "echo a"),
			curr: spec([]string{"/etc/a"}, "echo a"),
			want: []api.ControlPlaneConfigField{},
		},
		"none to something records the files and the commands": {
			prev: &db.ControlPlaneConfigSpec{},
			curr: spec([]string{"/etc/a", "/etc/b"}, "echo a", "echo b"),
			want: []api.ControlPlaneConfigField{
				{
					Field: "hostCustomization.preBootstrap", From: ptrString("none"),
					To: `files: ["/etc/a" root:root 0600, "/etc/b" root:root 0600], commands: ["echo a", "echo b"]`,
				},
			},
		},
		"a swapped file shows its path": {
			prev: spec([]string{"/etc/a"}, "echo a"),
			curr: spec([]string{"/etc/b"}, "echo a"),
			want: []api.ControlPlaneConfigField{
				{
					Field: "hostCustomization.preBootstrap",
					From:  ptrString(`files: ["/etc/a" root:root 0600], commands: ["echo a"]`),
					To:    `files: ["/etc/b" root:root 0600], commands: ["echo a"]`,
				},
			},
		},
		"a path containing a comma differs from two paths": {
			prev: spec([]string{"/etc/a, /etc/b"}),
			curr: spec([]string{"/etc/a", "/etc/b"}),
			want: []api.ControlPlaneConfigField{
				{
					Field: "hostCustomization.preBootstrap",
					From:  ptrString(`files: ["/etc/a, /etc/b" root:root 0600], commands: []`),
					To:    `files: ["/etc/a" root:root 0600, "/etc/b" root:root 0600], commands: []`,
				},
			},
		},
		"a changed permission shows on both sides": {
			prev: spec([]string{"/etc/a"}),
			curr: &db.ControlPlaneConfigSpec{HostCustomization: &db.HostCustomization{PreBootstrap: &db.HostCustomizationStep{
				Files: []db.HostCustomizationFile{{Path: "/etc/a", Content: "s3cret", Owner: "root:root", Permissions: "0640"}},
			}}},
			want: []api.ControlPlaneConfigField{
				{
					Field: "hostCustomization.preBootstrap",
					From:  ptrString(`files: ["/etc/a" root:root 0600], commands: []`),
					To:    `files: ["/etc/a" root:root 0640], commands: []`,
				},
			},
		},
		"a changed command shows its text": {
			prev: spec([]string{"/etc/a"}, "echo a"),
			curr: spec([]string{"/etc/a"}, "echo b"),
			want: []api.ControlPlaneConfigField{
				{
					Field: "hostCustomization.preBootstrap",
					From:  ptrString(`files: ["/etc/a" root:root 0600], commands: ["echo a"]`),
					To:    `files: ["/etc/a" root:root 0600], commands: ["echo b"]`,
				},
			},
		},
		"clearing it is recorded": {
			prev: spec([]string{"/etc/a"}, "echo a"),
			curr: &db.ControlPlaneConfigSpec{},
			want: []api.ControlPlaneConfigField{
				{Field: "hostCustomization.preBootstrap", From: ptrString(`files: ["/etc/a" root:root 0600], commands: ["echo a"]`), To: "none"},
			},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := controlPlaneConfigDiff(tt.prev, tt.curr)

			assert.Equal(t, tt.want, got)
			for _, field := range got {
				assert.NotContains(t, field.To, "s3cret")
			}
		})
	}
}

func TestGetClusterControlPlaneConfigHistory(t *testing.T) {
	ctx := context.Background()
	clusterID := uuid.MustParse("550e8400-e29b-41d4-a716-446655440001")

	cfg1 := uuid.MustParse("11111111-0000-0000-0000-000000000001")
	cfg2 := uuid.MustParse("11111111-0000-0000-0000-000000000002")
	cfg3 := uuid.MustParse("11111111-0000-0000-0000-000000000003")
	cfg4 := uuid.MustParse("11111111-0000-0000-0000-000000000004")

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	t.Run("returns ordered history with diffs and current marker", func(t *testing.T) {
		cluster := db.Cluster{ID: clusterID}
		// cfg2 is the cluster's current desired snapshot.
		cluster.ControlPlaneConfig.ConfigurationID = cfg2

		cfg1Spec := db.ControlPlaneConfigSpec{KubernetesVersion: "1.33.6"}
		cfg1Spec.SetNico(db.NicoControlPlaneProvider{Release: "os-v1", ConfigProfile: "cfg-v1"})
		cfg2Spec := db.ControlPlaneConfigSpec{KubernetesVersion: "1.34.2"}
		cfg2Spec.SetNico(db.NicoControlPlaneProvider{Release: "os-v1", ConfigProfile: "cfg-v1"})
		cfg3Spec := db.ControlPlaneConfigSpec{KubernetesVersion: "1.34.2", TeleportEnabled: true, SchedulerExtraArgs: map[string]string{"v": "4"}}
		cfg3Spec.SetNico(db.NicoControlPlaneProvider{Release: "os-v2", ConfigProfile: "cfg-v1"})

		mockDB := &testutil.MockDB{}
		mockDB.On("GetCluster", mock.Anything, clusterID).Return(cluster, nil)
		mockDB.On("ListControlPlaneConfigurationsByCluster", mock.Anything, clusterID).Return(
			[]db.ControlPlaneConfiguration{
				{
					ID:        cfg1,
					ClusterID: clusterID,
					CreatedAt: base,
					Config:    cfg1Spec,
				},
				{
					ID:           cfg2,
					ClusterID:    clusterID,
					CreatedAt:    base.Add(time.Hour),
					ChangeReason: "bump kubernetes version",
					CreatedBy:    "operator@example.com",
					Config:       cfg2Spec,
				},
				{
					ID:        cfg3,
					ClusterID: clusterID,
					CreatedAt: base.Add(2 * time.Hour),
					Config:    cfg3Spec,
				},
				{
					// Identical to cfg3: a snapshot with a predecessor but no
					// rollout-relevant change. changedFields must still be [].
					ID:        cfg4,
					ClusterID: clusterID,
					CreatedAt: base.Add(3 * time.Hour),
					Config:    cfg3Spec,
				},
			}, nil,
		)

		svc := clusterService{db: mockDB}
		resp, err := svc.GetClusterControlPlaneConfigHistory(ctx, api.GetClusterControlPlaneConfigHistoryRequestObject{ClusterID: clusterID})
		require.NoError(t, err)

		out, ok := resp.(api.GetClusterControlPlaneConfigHistory200JSONResponse)
		require.True(t, ok, "expected 200 response, got %T", resp)
		require.Len(t, out.Changes, 4)

		// Oldest snapshot: no previous, so no changed fields — but a non-nil
		// slice so it serializes as [] (a required field), never null.
		assert.Equal(t, cfg1, out.Changes[0].ConfigurationID)
		assert.False(t, out.Changes[0].IsCurrent)
		require.NotNil(t, out.Changes[0].ChangedFields)
		assert.Empty(t, out.Changes[0].ChangedFields)

		// Unchanged snapshot with a predecessor: also a non-nil empty slice, not nil.
		assert.Equal(t, cfg4, out.Changes[3].ConfigurationID)
		require.NotNil(t, out.Changes[3].ChangedFields)
		assert.Empty(t, out.Changes[3].ChangedFields)

		// Second snapshot: only the Kubernetes version changed, and it is current.
		assert.Equal(t, cfg2, out.Changes[1].ConfigurationID)
		assert.True(t, out.Changes[1].IsCurrent)
		assert.Equal(t, "bump kubernetes version", out.Changes[1].ChangeReason)
		assert.Equal(t, "operator@example.com", out.Changes[1].CreatedBy)
		require.Len(t, out.Changes[1].ChangedFields, 1)
		assert.Equal(t, "kubernetesVersion", out.Changes[1].ChangedFields[0].Field)
		require.NotNil(t, out.Changes[1].ChangedFields[0].From)
		assert.Equal(t, "1.33.6", *out.Changes[1].ChangedFields[0].From)
		assert.Equal(t, "1.34.2", out.Changes[1].ChangedFields[0].To)

		// Third snapshot: release, teleport and the scheduler's arguments changed; not current.
		assert.Equal(t, cfg3, out.Changes[2].ConfigurationID)
		assert.False(t, out.Changes[2].IsCurrent)
		fields := map[string]string{}
		for _, f := range out.Changes[2].ChangedFields {
			fields[f.Field] = f.To
		}
		assert.Equal(t, "os-v2", fields["release"])
		assert.Equal(t, "true", fields["teleportEnabled"])
		assert.JSONEq(t, `{"v":"4"}`, fields["scheduler.extraArgs"])
		assert.NotContains(t, fields, "kubernetesVersion")

		mockDB.AssertExpectations(t)
	})

	t.Run("unknown cluster returns 404", func(t *testing.T) {
		mockDB := &testutil.MockDB{}
		mockDB.On("GetCluster", mock.Anything, clusterID).Return(db.Cluster{}, db.ErrNotFound)

		svc := clusterService{db: mockDB}
		resp, err := svc.GetClusterControlPlaneConfigHistory(ctx, api.GetClusterControlPlaneConfigHistoryRequestObject{ClusterID: clusterID})
		require.NoError(t, err)
		_, ok := resp.(api.GetClusterControlPlaneConfigHistory404Response)
		assert.True(t, ok, "expected 404 response, got %T", resp)
		mockDB.AssertExpectations(t)
	})

	t.Run("no snapshots returns empty change list", func(t *testing.T) {
		mockDB := &testutil.MockDB{}
		mockDB.On("GetCluster", mock.Anything, clusterID).Return(db.Cluster{ID: clusterID}, nil)
		mockDB.On("ListControlPlaneConfigurationsByCluster", mock.Anything, clusterID).Return([]db.ControlPlaneConfiguration{}, nil)

		svc := clusterService{db: mockDB}
		resp, err := svc.GetClusterControlPlaneConfigHistory(ctx, api.GetClusterControlPlaneConfigHistoryRequestObject{ClusterID: clusterID})
		require.NoError(t, err)
		out, ok := resp.(api.GetClusterControlPlaneConfigHistory200JSONResponse)
		require.True(t, ok, "expected 200 response, got %T", resp)
		assert.Empty(t, out.Changes)
		mockDB.AssertExpectations(t)
	})
}
