// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package spiffe

import (
	"context"
	"fmt"

	entryv1 "github.com/spiffe/spire-api-sdk/proto/spire/api/server/entry/v1"
	typesv1 "github.com/spiffe/spire-api-sdk/proto/spire/api/types"
	"google.golang.org/grpc"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
)

// RegisteredPaths returns the SPIFFE ID paths of the SPIRE server's registration entries under parentID. Deleting a
// ClusterStaticEntry only asks the SPIRE controller manager to remove its entry; this reads what SPIRE still serves.
func RegisteredPaths(ctx context.Context, cfg config.Config, parentID string) ([]string, error) {
	parent, err := spiffeIDProtoFromString(parentID)
	if err != nil {
		return nil, fmt.Errorf("failed to parse parent SPIFFE ID: %w", err)
	}
	var paths []string
	err = withServerConn(ctx, cfg, func(conn *grpc.ClientConn) error {
		client := entryv1.NewEntryClient(conn)
		pageToken := ""
		for {
			resp, err := client.ListEntries(ctx, &entryv1.ListEntriesRequest{
				Filter:     &entryv1.ListEntriesRequest_Filter{ByParentId: parent},
				OutputMask: &typesv1.EntryMask{SpiffeId: true},
				PageToken:  pageToken,
				PageSize:   100,
			})
			if err != nil {
				return fmt.Errorf("failed to list SPIRE entries under %s: %w", parentID, err)
			}
			for _, entry := range resp.GetEntries() {
				paths = append(paths, entry.GetSpiffeId().GetPath())
			}
			pageToken = resp.GetNextPageToken()
			if pageToken == "" {
				return nil
			}
		}
	})
	return paths, err
}
