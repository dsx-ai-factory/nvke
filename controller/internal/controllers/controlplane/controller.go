// SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package controlplane provides controllers for managing Kubernetes control planes.
package controlplane

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/sdk/client"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/predicates"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/dsx-ai-factory/nvke/controller/internal/agent"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile/dbwrapper"
	dbfilters "github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile/filters"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
)

// Controller manages keyed control plane reconciliation for clusters.
// It handles scale-up, remediation, Kubernetes upgrades, and deprecated-node cleanup.
type Controller struct {
	cfg                      config.Config
	db                       *dbwrapper.DB
	logger                   *slog.Logger
	controllerTemporalClient client.Client
	k8sClient                ctrlclient.Client
	k8sReader                ctrlclient.Reader
	nodeAgentClient          agent.Client
}

// NewController creates a new control plane Controller.
func NewController(
	cfg config.Config,
	logger *slog.Logger,
	dbInstance *dbwrapper.DB,
	controllerTemporalClient client.Client,
	k8sClient ctrlclient.Client,
	k8sReader ctrlclient.Reader,
	nodeAgentClient agent.Client,
) *Controller {
	return &Controller{
		cfg:                      cfg,
		db:                       dbInstance,
		logger:                   logger.With("controller", "control-plane"),
		controllerTemporalClient: controllerTemporalClient,
		k8sClient:                k8sClient,
		k8sReader:                k8sReader,
		nodeAgentClient:          nodeAgentClient,
	}
}

// SetupWithManager wires the controller into controller-runtime. It reconciles a
// cluster when its database rows change, and when its CAPI Cluster reports the
// infrastructure provisioned.
func (c *Controller) SetupWithManager(mgr manager.Manager) error {
	return dbreconcile.AddController(mgr, dbreconcile.Controller{
		Name:       "control-plane-controller",
		Reconciler: c,
		Sources: []dbreconcile.Source{
			dbwrapper.NewClusterSource(c.db, dbfilters.Cluster{}),
			dbwrapper.NewNodePoolSource(c.db, dbfilters.NodePool{ControlPlane: ptr.To(true)}, nodePoolClusterKeys),
			dbwrapper.NewNodeSource(c.db, dbfilters.Node{ControlPlane: ptr.To(true)}, nodeClusterKeys),
		},
		Watches: []dbreconcile.KubeWatch{{
			Object:     &clusterv1.Cluster{},
			Namespace:  c.cfg.ManagementNamespaceOrDefault(),
			Map:        c.capiClusterKeys,
			Predicates: []predicate.Predicate{predicates.ClusterUpdateInfraProvisioned(mgr.GetScheme(), mgr.GetLogger())},
		}},
	})
}

// capiClusterKeys maps a CAPI Cluster to the cluster row of the same name.
func (c *Controller) capiClusterKeys(ctx context.Context, capiCluster ctrlclient.Object) []dbreconcile.Key {
	cluster, err := c.db.GetClusterByName(ctx, capiCluster.GetName())
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		c.logger.Warn("Could not look up the cluster of a changed CAPI Cluster", "clusterName", capiCluster.GetName(), "err", err)
		return nil
	}
	return []dbreconcile.Key{dbreconcile.ClusterKey(cluster.ID)}
}

func nodePoolClusterKeys(_ context.Context, nodePool db.NodePool) ([]dbreconcile.Key, error) {
	if nodePool.ClusterID == uuid.Nil {
		return nil, nil
	}
	return []dbreconcile.Key{dbreconcile.ClusterKey(nodePool.ClusterID)}, nil
}

func nodeClusterKeys(_ context.Context, node db.Node) ([]dbreconcile.Key, error) {
	if node.ClusterID == uuid.Nil {
		return nil, nil
	}
	return []dbreconcile.Key{dbreconcile.ClusterKey(node.ClusterID)}, nil
}

// Reconcile reconciles one cluster's control plane from a ClusterID root key.
func (c *Controller) Reconcile(ctx context.Context, key dbreconcile.Key) (reconcile.Result, error) {
	var (
		cluster db.Cluster
		requeue time.Duration
	)
	err := c.db.RunInTx(ctx, func(ctx context.Context, tx db.Tx) error {
		requeue = 0
		// Re-read under a row lock: the cluster may have been enqueued from a stale
		// event, so the reconciler could otherwise act on a stale snapshot and race
		// teardown (e.g. re-provision CP nodes for a cluster being deleted).
		lockedCluster, err := tx.GetClusterForUpdate(ctx, key.ID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				c.logger.Debug("cluster not found, skipping control-plane reconciliation", "clusterID", key.ID.String())
				return nil
			}
			return fmt.Errorf("locking cluster %s for reconcile: %w", key.ID, err)
		}

		if lockedCluster.Conditions.Deleting.Status == db.ConditionStatusTrue {
			return nil
		}

		cluster = lockedCluster
		reconciler := newReconciler(c.cfg, c.logger, tx, c.controllerTemporalClient, c.k8sClient, c.k8sReader)
		if err := reconciler.reconcile(ctx, lockedCluster); err != nil {
			return err
		}
		requeue = reconciler.requeue
		return nil
	})
	if err != nil {
		return reconcile.Result{}, err
	}
	result, err := c.reconcileNodeAgentUpgrade(ctx, cluster)
	if err != nil {
		return result, err
	}
	return mergeRequeue(result, requeue), nil
}

// mergeRequeue schedules a control-plane check-back only when the node-agent
// upgrade scheduled none. A cluster with a node-agent version already requeues
// within agentUpgradeRetryDelay, so the check-back matters only without one.
func mergeRequeue(result reconcile.Result, requeue time.Duration) reconcile.Result {
	if requeue > 0 && result.RequeueAfter <= 0 {
		result.RequeueAfter = requeue
	}
	return result
}
