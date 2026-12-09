// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package materialrelay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
)

const (
	// exportTimeout bounds each Export call, so one source that hangs can't use
	// up the caller's whole attempt.
	exportTimeout = 30 * time.Second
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

func protectionFor(mode db.SharedMaterialMode) (Protection, error) {
	switch mode {
	case db.SharedMaterialModeSealed:
		return ProtectionSealed, nil
	case db.SharedMaterialModeLegacy:
		return ProtectionUnspecified, ErrNotRelayCluster
	default:
		return ProtectionUnspecified, fmt.Errorf("%w %q", ErrUnknownMode, mode)
	}
}

// prepare returns the cluster's protection, and checks that node is one of
// the cluster's control-plane nodes, so a misrouted call never binds the
// cluster's material to another cluster's node or to a worker.
func prepare(cluster db.Cluster, node db.Node) (Protection, error) {
	protection, err := protectionFor(cluster.SharedMaterialMode)
	if err != nil {
		return ProtectionUnspecified, fmt.Errorf("cluster %s: %w", cluster.ID, err)
	}
	if node.ClusterID != cluster.ID || !node.ControlPlane {
		return ProtectionUnspecified, fmt.Errorf("node %s, cluster %s: %w", node.Name, cluster.ID, ErrNotClusterControlPlane)
	}
	return protection, nil
}

// Relay carries a cluster's shared material to each joining control-plane
// node. It makes one attempt per call and leaves retries to the caller;
// IsPermanent says which errors a retry can't fix. Agent errors already name
// the node they came from, so the relay returns them as they come, except that
// Join adds the joiner to an Export error, which names only the source.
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
	protection, err := prepare(cluster, joiner)
	if err != nil {
		return err
	}
	sources, err := r.sources(ctx, cluster.ID, joiner.ID)
	if err != nil {
		return err
	}

	// The request names no source, so one one-time key serves every source.
	recipient, err := r.agent.BeginReceive(ctx, joiner, cluster.ID, protection)
	if err != nil {
		return err
	}
	sealed, err := r.export(ctx, sources, recipient, cluster.ID, protection)
	if err != nil {
		return fmt.Errorf("joining node %s: %w", joiner.Name, err)
	}
	return r.agent.Install(ctx, joiner, sealed, cluster.ID, protection)
}

// export asks each source in turn to seal the shared material, and returns the
// first copy. It moves to the next source after an error tryNextSource
// accepts; any other error ends the export. When every source fails, it
// returns a transient error if any source failed with one, so the caller
// retries, and otherwise the last source's error.
func (r *Relay) export(
	ctx context.Context,
	sources []db.Node,
	recipient Recipient,
	clusterID uuid.UUID,
	protection Protection,
) (Sealed, error) {
	var transient, last error
	for _, source := range sources {
		sealed, err := r.exportFrom(ctx, source, recipient, clusterID, protection)
		if err == nil {
			return sealed, nil
		}
		if ctx.Err() != nil || !tryNextSource(err) {
			return Sealed{}, err
		}
		slog.WarnContext(ctx, "shared-material source failed; trying the next source",
			"cluster", clusterID, "source", source.Name, "err", err)
		last = err
		if transient == nil && !IsPermanent(err) {
			transient = err
		}
	}
	if transient != nil {
		return Sealed{}, transient
	}
	return Sealed{}, last
}

// tryNextSource reports whether Join tries the next source after err from
// Export: the source is unreachable or timed out, runs an agent without the
// relay, has no pin or another cluster's pin, or lacks the material.
func tryNextSource(err error) bool {
	nextSourceCodes := []codes.Code{codes.Unavailable, codes.DeadlineExceeded, codes.Unimplemented, codes.FailedPrecondition}
	return slices.Contains(nextSourceCodes, status.Code(err))
}

// exportFrom bounds one Export, so a source that hangs leaves time for the
// next.
func (r *Relay) exportFrom(
	ctx context.Context,
	source db.Node,
	recipient Recipient,
	clusterID uuid.UUID,
	protection Protection,
) (Sealed, error) {
	ctx, cancel := context.WithTimeout(ctx, exportTimeout)
	defer cancel()
	return r.agent.Export(ctx, source, recipient, clusterID, protection)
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

// IsPermanent reports whether a retry can't fix err: one of this package's
// named errors, db.ErrNotFound, or an agent error with code InvalidArgument,
// PermissionDenied, Unimplemented or FailedPrecondition. Any other error is
// transient.
func IsPermanent(err error) bool {
	if err == nil {
		return false
	}
	namedErrors := []error{
		ErrNotRelayCluster, ErrUnknownMode, ErrNotClusterControlPlane, ErrNoSource, db.ErrNotFound,
	}
	for _, named := range namedErrors {
		if errors.Is(err, named) {
			return true
		}
	}
	permanentCodes := []codes.Code{codes.InvalidArgument, codes.PermissionDenied, codes.Unimplemented, codes.FailedPrecondition}
	return slices.Contains(permanentCodes, status.Code(err))
}
