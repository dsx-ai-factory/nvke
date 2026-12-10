// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package capi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spiffe/go-spiffe/v2/spiffeid"
	spirev1alpha1 "github.com/spiffe/spire-controller-manager/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	"github.com/dsx-ai-factory/nvke/controller/internal/clients/shared"
	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/keys"
	"github.com/dsx-ai-factory/nvke/controller/internal/spiffe"
)

const (
	// orphanSweepInterval is how often managed entries are checked for a vanished node.
	orphanSweepInterval = 10 * time.Minute
	// orphanEntryGracePeriod keeps the sweep off entries young enough to race the node record they belong to.
	orphanEntryGracePeriod = time.Hour
	// legacyCWEManagedBy is the managed-by value the pre-import CWE wrote on host entries; its GC went with it.
	legacyCWEManagedBy = "cloud-workflow-engine"
	// spireEntryRemovalPoll is how often a held host checks whether SPIRE has removed its cluster-scoped entry.
	spireEntryRemovalPoll = 5 * time.Second
)

// nodeLister reads the NVKE node records that keep a host entry alive.
type nodeLister interface {
	ListNodes(ctx context.Context, filters db.NodeFilters) ([]db.Node, error)
}

// registeredPathsFunc returns the SPIFFE ID paths of the SPIRE server's entries under a parent ID.
type registeredPathsFunc func(ctx context.Context, parentID string) ([]string, error)

type MachineSpireEntryController struct {
	cfg         config.Config
	k8sClient   client.Client
	logger      *slog.Logger
	trustDomain string
	nodes       nodeLister
	// registeredPaths reads the SPIRE server, to release a cluster-scoped host only once its entry is gone.
	registeredPaths registeredPathsFunc
}

func NewMachineSpireEntryController(
	cfg config.Config,
	k8sClient client.Client,
	logger *slog.Logger,
	trustDomain string,
	nodes nodeLister,
) *MachineSpireEntryController {
	return &MachineSpireEntryController{
		cfg:         cfg,
		k8sClient:   k8sClient,
		logger:      logger,
		trustDomain: trustDomain,
		nodes:       nodes,
		registeredPaths: func(ctx context.Context, parentID string) ([]string, error) {
			return spiffe.RegisteredPaths(ctx, cfg, parentID)
		},
	}
}

func (c *MachineSpireEntryController) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.Add(manager.RunnableFunc(c.runOrphanSweep)); err != nil {
		return fmt.Errorf("failed to add orphan ClusterStaticEntry sweep: %w", err)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&clusterv1.Machine{}).
		Named("machine-spire-entry").
		Complete(c)
}

func (c *MachineSpireEntryController) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := c.logger.With("machineNamespace", req.Namespace, "machineName", req.Name)

	machine := &clusterv1.Machine{}
	if err := c.k8sClient.Get(ctx, req.NamespacedName, machine); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get machine: %w", err)
	}

	hostID := keys.MachineHostID.Value(machine.GetAnnotations())
	if !machine.DeletionTimestamp.IsZero() {
		return c.deleteMachineEntry(ctx, logger, machine, hostID)
	}

	if hostID == "" {
		logger.Debug("Machine has no host-id annotation, skipping ClusterStaticEntry reconciliation")
		return ctrl.Result{}, nil
	}

	spireAgentIDPath := keys.MachineSpireAgentSpiffeIDPath.Value(machine.GetAnnotations())
	if spireAgentIDPath == "" {
		logger.Info("Waiting for spire agent ID path to be set on Machine", "hostID", hostID)
		return ctrl.Result{}, nil
	}
	parentID := spiffeIDFromPath(c.trustDomain, spireAgentIDPath)
	nodeID, err := uuid.Parse(hostID)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("invalid host ID %q: %w", hostID, err)
	}
	agentConnection, ok := keys.MachineAgentConnection.Get(machine.GetAnnotations())
	if !ok {
		logger.Info("Waiting for agent-connection annotation to be set on Machine", "hostID", hostID)
		return ctrl.Result{}, nil
	}

	tlsJWT := strings.HasSuffix(agentConnection, keys.MachineAgentConnectionJWTSuffix)
	workloadSpiffeID := spiffe.NodeAgentID(
		c.trustDomain,
		c.cfg.NodeAgent.TLSJWT.SubjectTenant,
		c.cfg.NodeAgent.TLSJWT.SubjectService,
		nodeID,
		tlsJWT,
	)
	if cluster, scoped := keys.MachineAgentIdentityCluster.Get(machine.GetAnnotations()); scoped {
		clusterID, err := uuid.Parse(cluster)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("invalid agent identity cluster %q: %w", cluster, err)
		}
		// Without the hook, Cluster API could release the host while the entry still hands out the cluster's identity.
		if _, ok := machine.GetAnnotations()[shared.ClusterScopedSpireEntryHook]; !ok {
			logger.Info("Waiting for the pre-terminate hook before registering a cluster-scoped identity", "hostID", hostID)
			return ctrl.Result{}, nil
		}
		workloadSpiffeID = spiffe.ClusterScopedNodeAgentID(c.trustDomain, c.cfg.NodeAgent.TLSJWT.SubjectTenant, clusterID, nodeID, tlsJWT)
	}

	logger.Info("Applying ClusterStaticEntry for machine", "hostID", hostID, "parentID", parentID, "spiffeID", workloadSpiffeID)
	cseName := machineSpireEntryName(hostID)
	if err := c.applyClusterStaticEntry(ctx, cseName, workloadSpiffeID, parentID); err != nil {
		return ctrl.Result{}, err
	}

	logger.Info("ClusterStaticEntry applied for machine", "hostID", hostID, "parentID", parentID)

	// A re-provisioned host keeps its TPM parent ID, so a leaked entry for the old host ID would compete for the SVID.
	if err := c.deleteOrphanedSiblings(ctx, cseName, parentID); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// deleteOrphanedSiblings deletes managed entries sharing parentID with keepName whose node record is gone or being deleted.
func (c *MachineSpireEntryController) deleteOrphanedSiblings(ctx context.Context, keepName, parentID string) error {
	entries, err := c.listManagedEntries(ctx)
	if err != nil {
		return err
	}
	var siblings []*spirev1alpha1.ClusterStaticEntry
	for i := range entries {
		if entries[i].Name != keepName && entries[i].Spec.ParentID == parentID {
			siblings = append(siblings, &entries[i])
		}
	}
	if len(siblings) == 0 {
		return nil
	}

	live, err := c.liveNodeIDs(ctx, false)
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range siblings {
		if _, ok := live[entryNodeID(entry)]; ok {
			continue
		}
		if err := c.deleteEntry(ctx, entry, "sibling entry's node record is gone or being deleted"); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (c *MachineSpireEntryController) runOrphanSweep(ctx context.Context) error {
	ticker := time.NewTicker(orphanSweepInterval)
	defer ticker.Stop()
	for {
		if err := c.sweepOrphanedEntries(ctx, time.Now()); err != nil {
			c.logger.Error("Failed to sweep orphaned ClusterStaticEntries", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

// sweepOrphanedEntries deletes managed entries older than the grace period whose node has no record.
func (c *MachineSpireEntryController) sweepOrphanedEntries(ctx context.Context, now time.Time) error {
	entries, err := c.listManagedEntries(ctx)
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	existing, err := c.liveNodeIDs(ctx, true)
	if err != nil {
		return err
	}
	// Managed entries exist only for nodes, so no node record at all means a bad read, not a fleet of orphans.
	if len(existing) == 0 {
		c.logger.Warn("Skipping orphaned ClusterStaticEntry sweep: no node record", "entries", len(entries))
		return nil
	}
	var errs []error
	for i := range entries {
		entry := &entries[i]
		if _, ok := existing[entryNodeID(entry)]; ok {
			continue
		}
		if now.Sub(entry.CreationTimestamp.Time) < orphanEntryGracePeriod {
			continue
		}
		if err := c.deleteEntry(ctx, entry, "entry's node has no record"); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// listManagedEntries returns the host ClusterStaticEntries this controller, or the pre-import CWE, labeled.
func (c *MachineSpireEntryController) listManagedEntries(ctx context.Context) ([]spirev1alpha1.ClusterStaticEntry, error) {
	list := &spirev1alpha1.ClusterStaticEntryList{}
	if err := c.k8sClient.List(ctx, list); err != nil {
		return nil, fmt.Errorf("failed to list cluster static entries: %w", err)
	}
	managed := make([]spirev1alpha1.ClusterStaticEntry, 0, len(list.Items))
	for _, entry := range list.Items {
		if entry.DeletionTimestamp.IsZero() && isManagedHostEntry(&entry) {
			managed = append(managed, entry)
		}
	}
	return managed, nil
}

func isManagedHostEntry(entry *spirev1alpha1.ClusterStaticEntry) bool {
	labels := entry.GetLabels()
	if keys.ManagedBy.Value(labels) == constants.FieldManagerMachineSpireEntry {
		return true
	}
	return labels[keys.ManagedBy.Legacy()] == legacyCWEManagedBy && strings.HasPrefix(entry.Name, machineSpireEntryName(""))
}

// liveNodeIDs returns the IDs of nodes with an NVKE record, the source of truth for which nodes run an agent. An adopted
// control-plane node has a record and no Machine, so its operator-applied entry stays. Unless includeDeleting, a record
// being deleted is left out.
func (c *MachineSpireEntryController) liveNodeIDs(ctx context.Context, includeDeleting bool) (map[string]struct{}, error) {
	nodes, err := c.nodes.ListNodes(ctx, db.NodeFilters{})
	if err != nil {
		return nil, fmt.Errorf("failed to list nodes: %w", err)
	}
	ids := make(map[string]struct{}, len(nodes))
	for i := range nodes {
		if !includeDeleting && nodes[i].Conditions.Deleting.Status == db.ConditionStatusTrue {
			continue
		}
		ids[nodes[i].ID.String()] = struct{}{}
	}
	return ids, nil
}

// entryNodeID returns the node ID that ends the entry's SPIFFE ID, in both the host and the TLS JWT form, or "" if it has
// none. Matching on the SPIFFE ID rather than the name keeps an operator's entry whatever it is called.
func entryNodeID(entry *spirev1alpha1.ClusterStaticEntry) string {
	id, err := spiffeid.FromString(entry.Spec.SPIFFEID)
	if err != nil {
		return ""
	}
	nodeID, err := uuid.Parse(path.Base(id.Path()))
	if err != nil {
		return ""
	}
	return nodeID.String()
}

func (c *MachineSpireEntryController) deleteEntry(ctx context.Context, entry *spirev1alpha1.ClusterStaticEntry, reason string) error {
	if err := c.k8sClient.Delete(ctx, entry, client.Preconditions{UID: &entry.UID}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete cluster static entry %s: %w", entry.Name, err)
	}
	c.logger.Info("Deleted orphaned ClusterStaticEntry",
		"name", entry.Name, "parentID", entry.Spec.ParentID, "spiffeID", entry.Spec.SPIFFEID, "reason", reason)
	return nil
}

func (c *MachineSpireEntryController) applyClusterStaticEntry(ctx context.Context, name, workloadSpiffeID, parentID string) error {
	cse := &spirev1alpha1.ClusterStaticEntry{
		TypeMeta: metav1.TypeMeta{
			APIVersion: spirev1alpha1.SchemeGroupVersion.String(),
			Kind:       "ClusterStaticEntry",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				keys.ManagedBy.String(): constants.FieldManagerMachineSpireEntry,
			},
		},
		Spec: spirev1alpha1.ClusterStaticEntrySpec{
			ClassName: c.cfg.SpireClassName,
			ParentID:  parentID,
			Selectors: []string{"unix:uid:0"},
			SPIFFEID:  workloadSpiffeID,
		},
	}

	if err := c.k8sClient.Patch(
		ctx,
		cse,
		client.Apply,
		client.FieldOwner(constants.FieldManagerMachineSpireEntry),
		client.ForceOwnership,
	); err != nil {
		return fmt.Errorf("failed to apply cluster static entry %s: %w", name, err)
	}

	return nil
}

// deleteMachineEntry deletes a deleting Machine's entry and then releases the Machine's pre-terminate hook, if it has
// one, so Cluster API releases the host only once the SPIRE server no longer serves the entry. Deleting the
// ClusterStaticEntry is not enough: the SPIRE controller manager removes the registration in its own reconcile, and a
// reprovisioned TPM host keeps its parent ID, so a registration left behind would hand the next tenant this identity.
func (c *MachineSpireEntryController) deleteMachineEntry(
	ctx context.Context,
	logger *slog.Logger,
	machine *clusterv1.Machine,
	hostID string,
) (ctrl.Result, error) {
	_, hooked := machine.GetAnnotations()[shared.ClusterScopedSpireEntryHook]
	if hostID == "" {
		if hooked {
			// The entry is named after the host ID, so it cannot be found. Hold the host rather than release an identity.
			logger.Error("Holding the host: a cluster-scoped Machine lost its host-id, so its SPIRE entry cannot be deleted",
				"hook", shared.ClusterScopedSpireEntryHook)
		}
		return ctrl.Result{}, nil
	}
	if err := c.deleteClusterStaticEntry(ctx, hostID); err != nil {
		return ctrl.Result{}, err
	}
	if !hooked {
		return ctrl.Result{}, nil
	}
	registered, err := c.clusterIdentityRegistered(ctx, machine, hostID)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("holding the host until SPIRE confirms its cluster-scoped entry is gone: %w", err)
	}
	if registered {
		logger.Info("Holding the host until SPIRE removes its cluster-scoped entry", "hostID", hostID)
		return ctrl.Result{RequeueAfter: spireEntryRemovalPoll}, nil
	}
	patch := client.MergeFrom(machine.DeepCopy())
	delete(machine.Annotations, shared.ClusterScopedSpireEntryHook)
	if err := c.k8sClient.Patch(ctx, machine, patch); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, fmt.Errorf("failed to release the pre-terminate hook on machine %s: %w", machine.Name, err)
	}
	logger.Info("Deleted the cluster-scoped SPIRE entry and released the host", "hostID", hostID)
	return ctrl.Result{}, nil
}

// clusterIdentityRegistered reports whether the SPIRE server still has an entry under the Machine's parent ID that
// hands out its cluster-scoped identity. Both ID forms end in the cluster path, so neither the trust domain nor the
// transport matters here.
func (c *MachineSpireEntryController) clusterIdentityRegistered(ctx context.Context, machine *clusterv1.Machine, hostID string) (bool, error) {
	parentPath := keys.MachineSpireAgentSpiffeIDPath.Value(machine.GetAnnotations())
	if parentPath == "" {
		// Reconcile applies no entry before the path is set, and nothing clears the path once it is, so a Machine
		// deleted before its SPIRE identity source was ready never had a registration.
		return false, nil
	}
	cluster := keys.MachineAgentIdentityCluster.Value(machine.GetAnnotations())
	clusterID, err := uuid.Parse(cluster)
	if err != nil {
		return false, fmt.Errorf("invalid agent identity cluster %q: %w", cluster, err)
	}
	nodeID, err := uuid.Parse(hostID)
	if err != nil {
		return false, fmt.Errorf("invalid host ID %q: %w", hostID, err)
	}
	paths, err := c.registeredPaths(ctx, spiffeIDFromPath(c.trustDomain, parentPath))
	if err != nil {
		return false, err
	}
	clusterPath := spiffe.ClusterScopedNodeAgentPath(clusterID, nodeID)
	for _, p := range paths {
		if strings.HasSuffix(p, clusterPath) {
			return true, nil
		}
	}
	return false, nil
}

func (c *MachineSpireEntryController) deleteClusterStaticEntry(ctx context.Context, hostID string) error {
	cse := &spirev1alpha1.ClusterStaticEntry{}
	cse.SetName(machineSpireEntryName(hostID))
	if err := c.k8sClient.Delete(ctx, cse); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("failed to delete cluster static entry %s: %w", cse.GetName(), err)
	}
	return nil
}

func machineSpireEntryName(hostID string) string {
	return fmt.Sprintf("host-%s", hostID)
}

func spiffeIDFromPath(trustDomain, path string) string {
	if strings.HasPrefix(path, "/") {
		return fmt.Sprintf("spiffe://%s%s", trustDomain, path)
	}
	return fmt.Sprintf("spiffe://%s/%s", trustDomain, path)
}
