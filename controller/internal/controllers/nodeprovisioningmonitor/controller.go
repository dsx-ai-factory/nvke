// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package nodeprovisioningmonitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile/dbwrapper"
	dbfilters "github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile/filters"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/metrics"
	"github.com/dsx-ai-factory/nvke/controller/internal/nodes"
)

// Controller watches nodes that are in provisioning
// and recycles them once they exceed the configured timeout.
type Controller struct {
	cfg    config.Config
	db     *dbwrapper.DB
	logger *slog.Logger
}

// expiry is the timeout a provisioning node exceeded and how the monitor reports its recycle.
type expiry struct {
	reason       string
	recordGiveup func(siteID, clusterID, nodePoolID, clusterName, nodePoolName string)
	logAttrs     []any
}

func NewController(
	cfg config.Config,
	logger *slog.Logger,
	dbInstance *dbwrapper.DB,
) *Controller {
	return &Controller{
		cfg:    cfg,
		db:     dbInstance,
		logger: logger,
	}
}

func (c *Controller) SetupWithManager(mgr manager.Manager) error {
	return dbreconcile.SetupController(
		mgr,
		"node-provisioning-monitor",
		c,
		dbwrapper.NewNodeSource(c.db, dbfilters.Node{
			Provisioning: ptr.To(true),
			Deleting:     ptr.To(false),
		}),
	)
}

func (c *Controller) Reconcile(ctx context.Context, key dbreconcile.Key) (reconcile.Result, error) {
	if c.cfg.NodeProvisioningTimeout <= 0 && c.cfg.NodeBootRemediationBootTimeout <= 0 {
		c.logger.Debug("Node provisioning monitor disabled, skipping reconciliation", "nodeID", key.ID)
		return reconcile.Result{}, nil
	}

	result := reconcile.Result{}
	err := c.db.RunInTx(ctx, func(ctx context.Context, tx db.Tx) error {
		node, err := tx.GetNodeForUpdate(ctx, key.ID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				c.logger.Debug("Node not found, skipping provisioning monitor reconciliation", "nodeID", key.ID)
				return nil
			}
			return fmt.Errorf("failed to get node %s: %w", key.ID, err)
		}

		result, err = c.reconcile(ctx, tx, node)
		return err
	})
	return result, err
}

func (c *Controller) reconcile(ctx context.Context, tx db.Tx, dbNode db.Node) (reconcile.Result, error) {
	exceeded, requeueAfter := c.exceededTimeout(time.Now(), dbNode)
	if exceeded == nil {
		return reconcile.Result{RequeueAfter: requeueAfter}, nil
	}

	_, nodePool, err := nodes.GetNodeContext(ctx, tx, dbNode)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to resolve node context for node %s: %w", dbNode.ID, err)
	}

	logger := c.logger.With(
		"clusterID", nodePool.ClusterID,
		"nodePoolID", nodePool.ID,
		"nodePoolName", nodePool.Name,
		"nodeID", dbNode.ID,
		"nodeName", dbNode.Name,
		"forgeInstanceID", dbNode.NicoForgeInstanceID(),
		"forgeMachineID", dbNode.NicoForgeMachineID(),
	).With(exceeded.logAttrs...)

	if nodePool.ControlPlane {
		logger.Info("Provisioning monitor does not recycle control plane nodes, skipping stuck-node recycling")
		return reconcile.Result{}, nil
	}

	if nodePool.Conditions.Deleting.Status == db.ConditionStatusTrue {
		logger.Debug("Node pool is being deleted, skipping node recycling")
		return reconcile.Result{}, nil
	}

	if nodePool.ProvisioningMonitorDisabled {
		logger.Info("Provisioning monitor paused for node pool, skipping stuck-node recycling")
		return reconcile.Result{}, nil
	}

	cluster, err := tx.GetCluster(ctx, nodePool.ClusterID)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to get cluster for node %s: %w", dbNode.ID, err)
	}

	logger.Warn("Recycling worker node stuck in provisioning")
	err = nodes.DeleteWithTx(ctx, tx, dbNode.ID,
		nodes.WithReason(exceeded.reason),
		// Controller already filters pool/CP; skip live-API guard so recycle
		// does not take the cluster row lock.
		nodes.WithSkipLiveDeleteGuard(),
	)
	if err != nil {
		return reconcile.Result{}, fmt.Errorf("failed to recycle node %s stuck provisioning: %w", dbNode.ID, err)
	}

	exceeded.recordGiveup(
		cluster.NicoSiteID().String(),
		nodePool.ClusterID.String(),
		nodePool.ID.String(),
		cluster.Name,
		nodePool.Name,
	)

	return reconcile.Result{}, nil
}

// exceededTimeout returns the exceeded timeout, or nil and the time until the nearest one expires.
func (c *Controller) exceededTimeout(now time.Time, node db.Node) (*expiry, time.Duration) {
	var requeueAfter time.Duration
	if timeout := c.cfg.NodeProvisioningTimeout; timeout > 0 {
		age, expired := shouldRecycleProvisioningNode(now, node, timeout)
		if expired {
			return &expiry{
				reason:       fmt.Sprintf("Node provisioning exceeded timeout of %s", timeout),
				recordGiveup: metrics.RecordNodeProvisioningGiveup,
				logAttrs:     []any{"nodeProvisioningTimeout", timeout.String(), "provisioningAge", age.String()},
			}, 0
		}
		if age > 0 {
			requeueAfter = timeout - age
		}
	}
	if timeout := c.cfg.NodeBootRemediationBootTimeout; timeout > 0 {
		age, expired := shouldRecycleBootingNode(now, node, timeout)
		if expired {
			return &expiry{
				reason:       fmt.Sprintf("Node boot exceeded timeout of %s", timeout),
				recordGiveup: metrics.RecordNodeBootGiveup,
				logAttrs:     []any{"nodeBootTimeout", timeout.String(), "bootAge", age.String()},
			}, 0
		}
		if age > 0 {
			remaining := timeout - age
			if requeueAfter > 0 {
				remaining = min(remaining, requeueAfter)
			}
			requeueAfter = remaining
		}
	}
	return nil, requeueAfter
}

func shouldRecycleProvisioningNode(now time.Time, node db.Node, timeout time.Duration) (time.Duration, bool) {
	if node.Conditions.Provisioning.Status != db.ConditionStatusTrue {
		return 0, false
	}
	if node.Conditions.Provisioned.Status == db.ConditionStatusTrue {
		return 0, false
	}
	if node.Conditions.Deleting.Status == db.ConditionStatusTrue {
		return 0, false
	}

	// Control-plane nodes only: their join is serialized by the control-plane
	// controller and handled separately, so stop at ReadyToJoin instead of
	// counting the serial-join queue wait as stuck host provisioning. Workers
	// auto-join inline, so keep monitoring them through join (until Provisioned).
	if node.ControlPlane && node.Conditions.ReadyToJoin.Status == db.ConditionStatusTrue {
		return 0, false
	}

	provisioningStartedAt := node.Conditions.Provisioning.LastTransitionTime
	if provisioningStartedAt.IsZero() {
		provisioningStartedAt = node.CreatedAt
	}

	provisioningAge := now.Sub(provisioningStartedAt)
	shouldRecycle := provisioningAge > timeout

	return provisioningAge, shouldRecycle
}

// shouldRecycleBootingNode returns a worker's boot age and if timeout passed before ReadyToJoin.
func shouldRecycleBootingNode(now time.Time, node db.Node, timeout time.Duration) (time.Duration, bool) {
	conditions := node.Conditions
	if node.ControlPlane ||
		conditions.Deleting.Status == db.ConditionStatusTrue ||
		conditions.ReadyToJoin.Status == db.ConditionStatusTrue {
		return 0, false
	}

	// Provisioning turns true and Pending false when the Machine gets its providerID.
	allocated := conditions.Provisioning.Status == db.ConditionStatusTrue && conditions.Pending.Status == db.ConditionStatusFalse
	if !allocated || conditions.Provisioning.LastTransitionTime.IsZero() {
		return 0, false
	}

	bootAge := now.Sub(conditions.Provisioning.LastTransitionTime)
	return bootAge, bootAge > timeout
}
