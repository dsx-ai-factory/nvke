// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package materialrelay

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
)

var (
	// ErrNotRelayCluster is returned for a legacy cluster. Callers check
	// UsesRelay first.
	ErrNotRelayCluster = errors.New("cluster does not use the shared-material relay")
	// ErrUnknownMode is returned for a cluster whose shared material mode is
	// neither sealed nor legacy.
	ErrUnknownMode = errors.New("unknown shared material mode")
	// ErrNotClusterControlPlane is returned when the node passed to Join isn't
	// a control-plane node of the cluster. No agent is called.
	ErrNotClusterControlPlane = errors.New("node is not a control-plane node of the cluster")
	// ErrNoSource is returned by Join when no other control-plane node is
	// joined, has an address and is free of a pending or running delete.
	ErrNoSource = errors.New("no joined control-plane node to export the shared material from")
)

// UsesRelay reports whether the cluster's control-plane nodes get their shared
// material through the relay. Only legacy reports false, so an unknown mode
// reaches Join and fails there instead of taking the legacy path.
func UsesRelay(cluster db.Cluster) bool {
	return cluster.SharedMaterialMode != db.SharedMaterialModeLegacy
}

// prepare checks that the cluster uses the relay and that node is one of the
// cluster's control-plane nodes, so a misrouted call never binds the cluster's
// material to another cluster's node or to a worker.
func prepare(cluster db.Cluster, node db.Node) error {
	switch cluster.SharedMaterialMode {
	case db.SharedMaterialModeSealed:
	case db.SharedMaterialModeLegacy:
		return fmt.Errorf("cluster %s: %w", cluster.ID, ErrNotRelayCluster)
	default:
		return fmt.Errorf("cluster %s: %w %q", cluster.ID, ErrUnknownMode, cluster.SharedMaterialMode)
	}
	if node.ClusterID != cluster.ID || !node.ControlPlane {
		return fmt.Errorf("node %s, cluster %s: %w", node.Name, cluster.ID, ErrNotClusterControlPlane)
	}
	return nil
}

// Relay carries a cluster's shared material to each joining control-plane
// node. It makes one attempt per call and leaves retries to the caller. Agent
// errors already name the node they came from, so the relay returns them as
// they come, except that Join adds the joiner to an Export error, which names
// only the source.
type Relay struct {
	agent Agent
	nodes NodeLister
}

// NewRelay returns a Relay that calls agents through agent and finds export
// sources through lister.
func NewRelay(agent Agent, lister NodeLister) *Relay {
	return &Relay{agent: agent, nodes: lister}
}

// Join carries the shared material to a joining control-plane node: the
// joiner makes a one-time key, a source node seals the material to it, and
// the joiner opens it, checks its keys and installs it. Each call makes a new
// one-time key.
func (r *Relay) Join(ctx context.Context, cluster db.Cluster, joiner db.Node) error {
	if err := prepare(cluster, joiner); err != nil {
		return err
	}
	sources, err := r.sources(ctx, cluster.ID, joiner.ID)
	if err != nil {
		return err
	}

	// The request names no source, so one one-time key serves every source.
	recipient, err := r.agent.BeginReceive(ctx, joiner, cluster.ID)
	if err != nil {
		return err
	}
	sealed, err := nodes.TryEachSource(ctx, sources, func(ctx context.Context, source db.Node) (Sealed, error) {
		return r.agent.Export(ctx, source, recipient, cluster.ID)
	})
	if err != nil {
		return fmt.Errorf("joining node %s: %w", joiner.Name, err)
	}
	return r.agent.Install(ctx, joiner, sealed, cluster.ID)
}

// sources returns the cluster's control-plane nodes that can export the shared
// material to the joiner, in the order nodes.JoinSourceCandidates sets.
func (r *Relay) sources(ctx context.Context, clusterID, joinerID uuid.UUID) ([]db.Node, error) {
	controlPlane := true
	controlPlaneNodes, err := r.nodes.ListNodes(ctx, db.NodeFilters{
		ClusterID:    &clusterID,
		ControlPlane: &controlPlane,
	})
	if err != nil {
		return nil, fmt.Errorf("list control-plane nodes of cluster %s: %w", clusterID, err)
	}
	sources := nodes.JoinSourceCandidates(controlPlaneNodes, joinerID)
	if len(sources) == 0 {
		return nil, fmt.Errorf("cluster %s: %w", clusterID, ErrNoSource)
	}
	return sources, nil
}
