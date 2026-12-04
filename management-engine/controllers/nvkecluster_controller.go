// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Controller setup and reconcile dispatch coordinate lifecycle work and status persistence.

package controllers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/version"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/cluster-api/util/finalizers"
	"sigs.k8s.io/cluster-api/util/patch"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/dsx-ai-factory/nvke/controller/api"
	internalv1 "github.com/dsx-ai-factory/nvke/management-engine/apis/v1"
	"github.com/dsx-ai-factory/nvke/management-engine/internal/nvkecontroller"
)

const (
	nvkeClusterFinalizer    = "service.nvke.nvidia.com/cluster-cleanup"
	defaultPollInterval     = 10 * time.Second
	clusterNameSuffix       = "-mgmt-eng"
	clusterNameMaxLength    = 55
	clusterTemplateKey      = "clusterTmpl"
	nodePoolTemplateKey     = "nodepoolTmpl"
	controlPlaneTemplateKey = "controlplaneTmpl"
)

// NVKEControllerClient is the existing REST API surface used by cluster reconciliation.
type NVKEControllerClient interface {
	FindByName(ctx context.Context, name string) (*api.Cluster, error)
	Create(ctx context.Context, request api.CreateClusterRequest) (*api.Cluster, error)
	Delete(ctx context.Context, id string) error
	FindNodePool(ctx context.Context, clusterName, name string) (*api.NodePool, error)
	CreateNodePool(ctx context.Context, request api.CreateNodePoolRequest) (*api.NodePool, error)
	UpdateNodePool(ctx context.Context, id string, request api.UpdateNodePoolRequest) (*api.NodePool, error)
	DeleteNodePool(ctx context.Context, id string) error
	Update(ctx context.Context, id string, request api.UpdateClusterRequest) (*api.Cluster, error)
}

// NVKEClusterReconciler coordinates cluster provisioning from declarative intent.
type NVKEClusterReconciler struct {
	client.Client
	NVKEController             NVKEControllerClient
	PollInterval               time.Duration
	InfraTemplateConfigMapName string
	InfraTemplateNamespace     string
}

// +kubebuilder:rbac:groups=service.nvke.nvidia.com,resources=nvkeclusters,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=service.nvke.nvidia.com,resources=nvkeclusters/status,verbs=update;patch
// +kubebuilder:rbac:groups=service.nvke.nvidia.com,resources=controlplaneclasses;clusterreleases;clusterreleasechannels;machineimages;nodeprofiles,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=namespaces,verbs=delete
// +kubebuilder:rbac:groups="",resources=configmaps,resourceNames=infra-templates,verbs=get,namespace=system

func (r *NVKEClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	log := ctrl.LoggerFrom(ctx)
	log.V(1).Info("reconciling NVKECluster")

	var cluster internalv1.NVKECluster
	if err := r.Get(ctx, req.NamespacedName, &cluster); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if r.NVKEController != nil {
		// Persist cleanup responsibility before making any provisioning request.
		added, err := finalizers.EnsureFinalizer(ctx, r.Client, &cluster, nvkeClusterFinalizer)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("ensure nvkecluster finalizer: %w", err)
		}
		if added {
			return ctrl.Result{}, nil
		}
	}

	patchHelper, err := patch.NewHelper(&cluster, r.Client)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("create nvkecluster patch helper: %w", err)
	}
	// Persist status on every return after this point.
	defer func() {
		if conditionErr := setNVKEClusterConditions(&cluster); conditionErr != nil {
			// If we have a terminal error but the set failed remove the terminal condition so we requeue
			for errors.Is(retErr, reconcile.TerminalError(nil)) {
				retErr = errors.Unwrap(retErr)
			}
			retErr = errors.Join(retErr, conditionErr)
		}

		patchOpts := []patch.Option{patch.WithOwnedConditions{Conditions: nvkeClusterOwnedConditions}}
		if retErr == nil && r.NVKEController != nil {
			// Persist the checkpoint with the remaining status
			patchOpts = append(patchOpts, patch.WithStatusObservedGeneration{})
		}
		if patchErr := patchHelper.Patch(ctx, &cluster, patchOpts...); client.IgnoreNotFound(patchErr) != nil {
			// If we have a terminal error but the set failed remove the terminal condition so we requeue
			for errors.Is(retErr, reconcile.TerminalError(nil)) {
				retErr = errors.Unwrap(retErr)
			}
			retErr = errors.Join(retErr, fmt.Errorf("patch nvkecluster: %w", patchErr))
		}
	}()

	if r.NVKEController == nil {
		propagateNVKEControllerConditions(&cluster, nil)
		return ctrl.Result{}, nil
	}
	if !cluster.DeletionTimestamp.IsZero() {
		return r.reconcileDelete(ctx, &cluster)
	}
	return r.reconcileCluster(ctx, &cluster)
}

func (r *NVKEClusterReconciler) reconcileCluster(ctx context.Context, cluster *internalv1.NVKECluster) (ctrl.Result, error) {
	var infraTemplate corev1.ConfigMap
	key := client.ObjectKey{Namespace: r.InfraTemplateNamespace, Name: r.InfraTemplateConfigMapName}
	if err := r.Get(ctx, key, &infraTemplate); err != nil {
		err = fmt.Errorf("get infrastructure template ConfigMap %s: %w", key, err)
		conditions.Set(cluster, metav1.Condition{
			Type:    internalv1.ClusterReconciledCondition,
			Status:  metav1.ConditionFalse,
			Reason:  internalv1.ReconcileFailedReason,
			Message: err.Error(),
		})
		return ctrl.Result{}, err
	}

	clusterTemplate := infraTemplate.Data[clusterTemplateKey]
	if strings.TrimSpace(clusterTemplate) == "" {
		err := fmt.Errorf("infrastructure template ConfigMap %s must contain non-empty data.%s", key, clusterTemplateKey)
		conditions.Set(cluster, metav1.Condition{
			Type:    internalv1.ClusterReconciledCondition,
			Status:  metav1.ConditionFalse,
			Reason:  internalv1.ReconcileFailedReason,
			Message: err.Error(),
		})
		return ctrl.Result{}, err
	}
	nodePoolTemplate := infraTemplate.Data[nodePoolTemplateKey]
	if strings.TrimSpace(nodePoolTemplate) == "" {
		err := fmt.Errorf("infrastructure template ConfigMap %s must contain non-empty data.%s", key, nodePoolTemplateKey)
		conditions.Set(cluster, metav1.Condition{
			Type:    internalv1.ClusterReconciledCondition,
			Status:  metav1.ConditionFalse,
			Reason:  internalv1.ReconcileFailedReason,
			Message: err.Error(),
		})
		return ctrl.Result{}, err
	}

	controlPlaneTemplate := infraTemplate.Data[controlPlaneTemplateKey]
	if strings.TrimSpace(controlPlaneTemplate) == "" {
		err := fmt.Errorf("infrastructure template ConfigMap %s must contain non-empty data.%s", key, controlPlaneTemplateKey)
		conditions.Set(cluster, metav1.Condition{
			Type:    internalv1.ClusterReconciledCondition,
			Status:  metav1.ConditionFalse,
			Reason:  internalv1.ReconcileFailedReason,
			Message: err.Error(),
		})
		return ctrl.Result{}, err
	}

	release, err := r.resolveClusterRelease(ctx, cluster)
	if err == nil {
		setReleaseSupportedCondition(cluster, release, time.Now())
	}
	var kubernetesVersion *version.Version
	if err == nil {
		kubernetesVersion, err = clusterReleaseKubernetesVersion(release)
	}
	var variables map[string]any
	if err == nil {
		variables, err = r.resolveReleaseTemplateVariables(ctx, release)
	}
	if err != nil {
		conditions.Set(cluster, metav1.Condition{
			Type:    internalv1.ClusterReconciledCondition,
			Status:  metav1.ConditionFalse,
			Reason:  internalv1.ReconcileFailedReason,
			Message: err.Error(),
		})
		return ctrl.Result{}, err
	}
	var clusterInfra api.InfraClusterProvider
	err = renderInfraTemplate(clusterTemplateKey, clusterTemplate, infraTemplateVariables(cluster, nil, variables), &clusterInfra)
	if err == nil && len(clusterInfra.Cluster) == 0 {
		err = fmt.Errorf("%s must contain a cluster manifest", clusterTemplateKey)
	}
	if err != nil {
		conditions.Set(cluster, metav1.Condition{
			Type:    internalv1.ClusterReconciledCondition,
			Status:  metav1.ConditionFalse,
			Reason:  internalv1.ReconcileFailedReason,
			Message: err.Error(),
		})
		return ctrl.Result{}, err
	}

	observedCluster, clusterErr := r.ensureCluster(ctx, cluster, &clusterInfra, controlPlaneTemplate, variables, kubernetesVersion.String())
	propagateNVKEControllerConditions(cluster, observedCluster)
	if clusterErr != nil {
		conditions.Set(cluster, metav1.Condition{
			Type:    internalv1.ClusterReconciledCondition,
			Status:  metav1.ConditionFalse,
			Reason:  internalv1.ReconcileFailedReason,
			Message: clusterErr.Error(),
		})
		if observedCluster == nil {
			return ctrl.Result{}, fmt.Errorf("ensure nvke controller cluster: %w", clusterErr)
		}
	}
	if observedCluster.Conditions.Deleting.Status == api.ConditionStatus("True") {
		deleteErr := errors.Join(clusterErr, fmt.Errorf("NVKE controller cluster %q is deleting", observedCluster.Name))
		conditions.Set(cluster, metav1.Condition{
			Type:    internalv1.ClusterReconciledCondition,
			Status:  metav1.ConditionFalse,
			Reason:  internalv1.ReconcileFailedReason,
			Message: deleteErr.Error(),
		})
		return ctrl.Result{}, deleteErr
	}
	if clusterErr == nil {
		cluster.Status.CurrentRelease = &internalv1.ReleaseReference{
			Name: internalv1.ResourceName(release.Name), Version: kubernetesVersion.String(),
		}
		conditions.Set(cluster, metav1.Condition{
			Type:   internalv1.ClusterReconciledCondition,
			Status: metav1.ConditionTrue,
			Reason: internalv1.ReconcileSucceededReason,
		})
	}
	var poolErr error
	desiredPools := make(map[internalv1.ResourceName]bool, len(cluster.Spec.NodePools))
	for i := range cluster.Spec.NodePools {
		pool := &cluster.Spec.NodePools[i]
		desiredPools[pool.Name] = true
		if err := r.reconcileNodePool(ctx, cluster, pool, nodePoolTemplate, observedCluster); err != nil {
			poolErr = errors.Join(poolErr, fmt.Errorf("reconcile node pool %q: %w", pool.Name, err))
		}
	}
	remainingPools := make([]internalv1.NodePoolStatus, 0, len(cluster.Status.NodePools))
	for _, status := range cluster.Status.NodePools {
		if desiredPools[status.Name] {
			remainingPools = append(remainingPools, status)
			continue
		}
		deleted, err := r.reconcileNodePoolDelete(ctx, cluster, &status, observedCluster)
		if err != nil {
			poolErr = errors.Join(poolErr, fmt.Errorf("remove node pool %q: %w", status.Name, err))
		}
		if err != nil || !deleted {
			remainingPools = append(remainingPools, status)
		}
	}
	cluster.Status.NodePools = remainingPools
	if poolErr != nil {
		conditions.Set(cluster, metav1.Condition{
			Type:    internalv1.NodePoolsReconciledCondition,
			Status:  metav1.ConditionFalse,
			Reason:  internalv1.ReconcileFailedReason,
			Message: poolErr.Error(),
		})
		return ctrl.Result{}, errors.Join(clusterErr, poolErr)
	}
	conditions.Set(cluster, metav1.Condition{
		Type:   internalv1.NodePoolsReconciledCondition,
		Status: metav1.ConditionTrue,
		Reason: internalv1.ReconcileSucceededReason,
	})
	if clusterErr != nil {
		return ctrl.Result{}, clusterErr
	}
	return ctrl.Result{RequeueAfter: r.PollInterval}, nil
}

func (r *NVKEClusterReconciler) resolveReleaseTemplateVariables(ctx context.Context, release *internalv1.ClusterRelease) (map[string]any, error) {
	var image internalv1.MachineImage
	imageName := string(release.Spec.MachineImageRef.Name)
	if err := r.Get(ctx, client.ObjectKey{Name: imageName}, &image); err != nil {
		return nil, fmt.Errorf("get MachineImage %q for ClusterRelease %q: %w", imageName, release.Name, err)
	}
	return releaseTemplateVariables(release.Spec.MachineInit, &image)
}

func releaseTemplateVariables(machineInit internalv1.MachineInit, image *internalv1.MachineImage) (map[string]any, error) {
	files := []internalv1.BootstrapFile{}
	commands := []string{}
	if bootstrap := machineInit.Bootstrap; bootstrap != nil {
		files = append(files, bootstrap.BootstrapFiles...)
		commands = append(commands, bootstrap.PreBootstrapCommands...)
	}
	filesJSON, err := json.Marshal(files)
	if err != nil {
		return nil, fmt.Errorf("marshal release bootstrap files: %w", err)
	}
	commandsJSON, err := json.Marshal(commands)
	if err != nil {
		return nil, fmt.Errorf("marshal release pre-bootstrap commands: %w", err)
	}
	// JSON encoding preserves the script's newlines and quotes inside the infra template.
	ipxeScript, err := json.Marshal(image.Spec.NICo.IPXEScript)
	if err != nil {
		return nil, fmt.Errorf("marshal image iPXE script: %w", err)
	}
	return map[string]any{
		"BootstrapFilesJSON":       string(filesJSON),
		"PreBootstrapCommandsJSON": string(commandsJSON),
		"IPXEScript":               string(ipxeScript),
	}, nil
}

type releaseUpgradeStrategy int

const (
	upgradeChannelDefault releaseUpgradeStrategy = iota
	upgradePatch
	upgradeBuild
	upgradePinned
)

func releaseUpgradeStrategyFor(requestedVersion *version.Version) releaseUpgradeStrategy {
	strategy := upgradeChannelDefault
	if requestedVersion != nil {
		switch len(requestedVersion.Components()) {
		case 2:
			strategy = upgradePatch
		case 3:
			strategy = upgradeBuild
		default:
			strategy = upgradePinned
		}
		// Pin prerelease selectors such as 1.34.4-custom.1.
		if requestedVersion.PreRelease() != "" {
			strategy = upgradePinned
		}
		// Pin build-metadata selectors such as 1.34.4+custom.1.
		if requestedVersion.BuildMetadata() != "" {
			strategy = upgradePinned
		}
	}
	return strategy
}

func (r *NVKEClusterReconciler) resolveClusterRelease(ctx context.Context, cluster *internalv1.NVKECluster) (*internalv1.ClusterRelease, error) {
	selection := cluster.Spec.Release.Channel
	var requestedVersion *version.Version
	if selection.Version != "" {
		var err error
		requestedVersion, err = version.Parse(selection.Version)
		if err != nil {
			return nil, fmt.Errorf("parse requested channel version %q: %w", selection.Version, err)
		}
	}
	var channel internalv1.ClusterReleaseChannel
	if err := r.Get(ctx, client.ObjectKey{Name: string(selection.Name)}, &channel); err != nil {
		return nil, fmt.Errorf("get ClusterReleaseChannel %q: %w", selection.Name, err)
	}

	versionUpgradeStrategy := releaseUpgradeStrategyFor(requestedVersion)

	// Resolve the allowed k8s versions we can use in the channel
	matchingVersions := make(map[string]*version.Version)
	for key := range channel.Spec.Releases {
		parsed, err := version.Parse(key)
		if err != nil {
			return nil, fmt.Errorf("parse channel %q version %q: %w", channel.Name, key, err)
		}
		if versionUpgradeStrategy == upgradePinned {
			if !parsed.EqualTo(requestedVersion) {
				continue
			}
			if parsed.PreRelease() != requestedVersion.PreRelease() {
				continue
			}
			// EqualTo ignores build metadata, but an exact pin must match it.
			if parsed.BuildMetadata() != requestedVersion.BuildMetadata() {
				continue
			}
		}
		if requestedVersion != nil {
			if parsed.Major() != requestedVersion.Major() {
				continue
			}
			if parsed.Minor() != requestedVersion.Minor() {
				continue
			}
		}
		if versionUpgradeStrategy == upgradeBuild {
			if len(parsed.Components()) < 3 {
				continue
			}
			if parsed.Patch() != requestedVersion.Patch() {
				continue
			}
		}
		matchingVersions[key] = parsed
	}

	// Sort the versions
	channelVersions := slices.SortedFunc(maps.Keys(matchingVersions), func(a, b string) int {
		if matchingVersions[a].GreaterThan(matchingVersions[b]) {
			return -1
		}
		if matchingVersions[a].LessThan(matchingVersions[b]) {
			return 1
		}
		return strings.Compare(a, b)
	})

	// Resolve the latest eligible release from the sorted list of k8s versions
	for _, channelVersion := range channelVersions {
		for _, candidate := range channel.Spec.Releases[channelVersion] {
			var release internalv1.ClusterRelease
			if err := r.Get(ctx, client.ObjectKey{Name: string(candidate.Name)}, &release); err != nil {
				return nil, fmt.Errorf("get ClusterRelease %q from channel %q: %w", candidate.Name, channel.Name, err)
			}
			if current := cluster.Status.CurrentRelease; current != nil {
				if candidate.Name == current.Name {
					return &release, nil
				}
				if time.Since(release.CreationTimestamp.Time) < candidate.MinimumUpgradeAge.Duration {
					continue
				}
			}
			if release.Spec.Lifecycle.Deprecated {
				continue
			}
			if release.Spec.Lifecycle.Hidden {
				continue
			}
			return &release, nil
		}
	}
	return nil, fmt.Errorf("channel %q has no valid releases for version %q", channel.Name, selection.Version)
}

func setReleaseSupportedCondition(cluster *internalv1.NVKECluster, release *internalv1.ClusterRelease, now time.Time) {
	condition := metav1.Condition{
		Type:    internalv1.ReleaseSupportedCondition,
		Status:  metav1.ConditionTrue,
		Reason:  internalv1.ReleaseSupportedReason,
		Message: fmt.Sprintf("Selected ClusterRelease %q is supported", release.Name),
	}
	deadline := release.Spec.Lifecycle.SupportedUntil
	if deadline != nil && !now.Before(deadline.Time) {
		condition.Status = metav1.ConditionFalse
		condition.Reason = internalv1.SupportExpiredReason
		condition.Message = fmt.Sprintf("Selected ClusterRelease %q support expired at %s; select a supported release", release.Name, deadline.UTC().Format(time.RFC3339))
	} else if release.Spec.Lifecycle.Deprecated {
		condition.Status = metav1.ConditionFalse
		condition.Reason = internalv1.ReleaseDeprecatedReason
		condition.Message = fmt.Sprintf("Selected ClusterRelease %q is deprecated; select a supported release", release.Name)
	} else if deadline != nil {
		condition.Message = fmt.Sprintf("Selected ClusterRelease %q is supported until %s", release.Name, deadline.UTC().Format(time.RFC3339))
	}
	conditions.Set(cluster, condition)
}

func clusterReleaseKubernetesVersion(release *internalv1.ClusterRelease) (*version.Version, error) {
	parsed, err := version.ParseSemantic(release.Spec.Kubernetes.Version)
	if err != nil {
		return nil, fmt.Errorf("ClusterRelease %q must declare an exact Kubernetes version in spec.kubernetes.version: %w", release.Name, err)
	}
	return parsed, nil
}

func (r *NVKEClusterReconciler) resolveNodeProfile(ctx context.Context, pool *internalv1.NodePool, pinned *internalv1.ReleaseReference) (*internalv1.NodeProfile, *internalv1.MachineImage, error) {
	var release *internalv1.NodeProfile
	if pinned != nil {
		var err error
		if release, err = r.getPinnedNodeProfile(ctx, pool, pinned); err != nil {
			return nil, nil, err
		}
	}
	if release == nil {
		var err error
		if release, err = r.matchNodeProfile(ctx, pool); err != nil {
			return nil, nil, err
		}
	}
	var image internalv1.MachineImage
	imageName := string(release.Spec.MachineImageRef.Name)
	if err := r.Get(ctx, client.ObjectKey{Name: imageName}, &image); err != nil {
		return nil, nil, fmt.Errorf("get MachineImage %q for NodeProfile %q: %w", imageName, release.Name, err)
	}
	return release, &image, nil
}

func (r *NVKEClusterReconciler) getPinnedNodeProfile(ctx context.Context, pool *internalv1.NodePool, pinned *internalv1.ReleaseReference) (*internalv1.NodeProfile, error) {
	var release internalv1.NodeProfile
	if err := r.Get(ctx, client.ObjectKey{Name: string(pinned.Name)}, &release); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get pinned NodeProfile %q: %w", pinned.Name, err)
	}
	if string(release.Spec.Profile)+":"+release.Spec.Tag != string(pool.NodeProfile) {
		return nil, nil
	}
	return &release, nil
}

func (r *NVKEClusterReconciler) matchNodeProfile(ctx context.Context, pool *internalv1.NodePool) (*internalv1.NodeProfile, error) {
	var list internalv1.NodeProfileList
	if err := r.List(ctx, &list); err != nil {
		return nil, fmt.Errorf("list NodeProfiles for node profile %q: %w", pool.NodeProfile, err)
	}
	var matches []*internalv1.NodeProfile
	for i := range list.Items {
		if string(list.Items[i].Spec.Profile)+":"+list.Items[i].Spec.Tag == string(pool.NodeProfile) {
			matches = append(matches, &list.Items[i])
		}
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("no NodeProfile publishes node profile %q", pool.NodeProfile)
	case 1:
	default:
		ctrl.LoggerFrom(ctx).Error(nil, "node profile is published by more than one NodeProfile", "nodeProfile", pool.NodeProfile, "count", len(matches))
		return nil, fmt.Errorf("node profile %q is published by more than one NodeProfile", pool.NodeProfile)
	}
	release := matches[0]
	if release.Spec.Lifecycle.Deprecated {
		return nil, fmt.Errorf("NodeProfile %q for node profile %q is deprecated", release.Name, pool.NodeProfile)
	}
	return release, nil
}

func renderInfraTemplate(name, body string, variables map[string]any, target any) error {
	tmpl, err := template.New(name).Option("missingkey=error").Parse(body)
	if err != nil {
		return fmt.Errorf("parse %s: %w", name, err)
	}
	var rendered bytes.Buffer
	if err := tmpl.Execute(&rendered, variables); err != nil {
		return fmt.Errorf("interpolate %s: %w", name, err)
	}
	if err := json.Unmarshal(rendered.Bytes(), target); err != nil {
		return fmt.Errorf("decode %s: %w", name, err)
	}
	return nil
}

func infraTemplateVariables(cluster *internalv1.NVKECluster, pool *internalv1.NodePool, releaseVariables map[string]any) map[string]any {
	variables := maps.Clone(releaseVariables)
	if cluster.Spec.Network != nil && cluster.Spec.Network.VPCID != "" {
		variables["VPCID"] = cluster.Spec.Network.VPCID
	}
	if pool == nil {
		return variables
	}
	if pool.InstanceType != "" {
		variables["InstanceType"] = string(pool.InstanceType)
	}
	if pool.VPCSubnetID != "" {
		variables["VPCSubnetID"] = pool.VPCSubnetID
	}
	return variables
}

// reconcileNodePool creates or updates a worker pool and reports its observed state.
// Existing pools can receive scaling and rollout changes even if profile resolution fails.
func (r *NVKEClusterReconciler) reconcileNodePool(ctx context.Context, cluster *internalv1.NVKECluster, pool *internalv1.NodePool, nodePoolTemplate string, observedCluster *api.Cluster) error {
	var status *internalv1.NodePoolStatus
	for i := range cluster.Status.NodePools {
		if cluster.Status.NodePools[i].Name == pool.Name {
			status = &cluster.Status.NodePools[i]
			break
		}
	}

	if status == nil {
		cluster.Status.NodePools = append(cluster.Status.NodePools, internalv1.NodePoolStatus{Name: pool.Name})
		status = &cluster.Status.NodePools[len(cluster.Status.NodePools)-1]
	}
	target := nodePoolConditionTarget{Object: cluster, Setter: status}

	observedPool, err := r.NVKEController.FindNodePool(ctx, observedCluster.Name, string(pool.Name))
	if errors.Is(err, nvkecontroller.ErrNotFound) {
		release, image, err := r.resolveNodeProfile(ctx, pool, status.CurrentRelease)
		if err != nil {
			return err
		}
		request, err := resolveNodePoolRequest(observedCluster.ID, pool)
		if err != nil {
			return fmt.Errorf("resolve node pool %q request: %w", pool.Name, err)
		}
		infra, err := renderNodePoolInfra(cluster, pool, nodePoolTemplate, release, image)
		if err != nil {
			return err
		}
		request.Infra = infra
		observedPool, err := r.NVKEController.CreateNodePool(ctx, request)
		if err != nil {
			return fmt.Errorf("create nvke controller node pool %q: %w", pool.Name, err)
		}
		status.ID = observedPool.ID.String()
		propagateNodePoolCounts(status, observedPool)
		status.CurrentRelease = &internalv1.ReleaseReference{Name: internalv1.ResourceName(release.Name), Version: release.Spec.Tag}
		propagateNodePoolConditions(target, observedPool)
		return setNodePoolConditions(target)
	}

	if err != nil {
		return fmt.Errorf("find nvke controller node pool %q: %w", pool.Name, err)
	}
	if observedPool.ClusterID != observedCluster.ID {
		return fmt.Errorf("node pool %q does not belong to cluster %q", pool.Name, observedCluster.Name)
	}
	status.ID = observedPool.ID.String()
	propagateNodePoolCounts(status, observedPool)
	if observedPool.Conditions.Deleting.Status == api.ConditionStatus("True") {
		propagateNodePoolConditions(target, observedPool)
		return setNodePoolConditions(target)
	}
	if pool.Replicas == nil || *pool.Replicas < 0 {
		return invalidNVKEControllerRequest("Node pool replicas must be a nonnegative count")
	}
	recycleBudget, err := nodePoolRecycleBudget(pool.Rollout, *pool.Replicas)
	if err != nil {
		return err
	}
	desiredCount := int(*pool.Replicas)
	var update api.UpdateNodePoolRequest
	if observedPool.DesiredNodeCount != desiredCount {
		update.DesiredNodeCount = &desiredCount
	}
	if observedPool.RecycleBudget != recycleBudget {
		update.RecycleBudget = &recycleBudget
	}
	if pool.Rollout != nil {
		if recycleBudget > 0 && observedPool.AutoModeDisabled {
			update.AutoModeDisabled = new(false)
		}
		// First-cut worker rollouts use no surge capacity.
		if observedPool.MaxSurge != nil && *observedPool.MaxSurge != 0 {
			update.MaxSurge = new(0)
		}
	}
	resolved, infra, resolveErr := r.resolveExistingNodeProfile(ctx, cluster, pool, nodePoolTemplate, status, observedPool)
	if infra != nil {
		update.Infra = &api.InfraNodePoolProviderUpdate{
			BootstrapFiles:     append([]api.CloudInitFile{}, infra.BootstrapFiles...),
			MachineTemplate:    infra.MachineTemplate,
			PreKubeadmCommands: append([]string{}, infra.PreKubeadmCommands...),
		}
	}
	if update != (api.UpdateNodePoolRequest{}) {
		updatedPool, err := r.NVKEController.UpdateNodePool(ctx, observedPool.ID.String(), update)
		if err != nil && infra != nil {
			return errors.Join(fmt.Errorf("update infra of nvke controller node pool %q for release %q: %w", pool.Name, resolved.Name, err), resolveErr)
		}
		if err != nil {
			return errors.Join(fmt.Errorf("update nvke controller node pool %q: %w", pool.Name, err), resolveErr)
		}
		observedPool = updatedPool
		propagateNodePoolCounts(status, observedPool)
	}
	if resolved != nil {
		status.CurrentRelease = resolved
	}
	propagateNodePoolConditions(target, observedPool)
	return errors.Join(resolveErr, setNodePoolConditions(target))
}

func (r *NVKEClusterReconciler) resolveExistingNodeProfile(ctx context.Context, cluster *internalv1.NVKECluster, pool *internalv1.NodePool, nodePoolTemplate string, status *internalv1.NodePoolStatus, observedPool *api.NodePool) (*internalv1.ReleaseReference, *api.InfraNodePoolProvider, error) {
	release, image, err := r.resolveNodeProfile(ctx, pool, status.CurrentRelease)
	if err != nil {
		return nil, nil, err
	}
	resolved := &internalv1.ReleaseReference{Name: internalv1.ResourceName(release.Name), Version: release.Spec.Tag}
	infra, err := renderNodePoolInfra(cluster, pool, nodePoolTemplate, release, image)
	if err != nil {
		return nil, nil, err
	}
	if apiequality.Semantic.DeepEqual(observedPool.Infra, infra) {
		return resolved, nil, nil
	}
	return resolved, infra, nil
}

func renderNodePoolInfra(cluster *internalv1.NVKECluster, pool *internalv1.NodePool, nodePoolTemplate string, release *internalv1.NodeProfile, image *internalv1.MachineImage) (*api.InfraNodePoolProvider, error) {
	variables, err := releaseTemplateVariables(release.Spec.MachineInit, image)
	if err != nil {
		return nil, err
	}
	var infra api.InfraNodePoolProvider
	if err := renderInfraTemplate(nodePoolTemplateKey, nodePoolTemplate, infraTemplateVariables(cluster, pool, variables), &infra); err != nil {
		return nil, err
	}
	if len(infra.MachineTemplate) == 0 {
		return nil, fmt.Errorf("%s must contain a machineTemplate manifest", nodePoolTemplateKey)
	}
	return &infra, nil
}

func (r *NVKEClusterReconciler) reconcileNodePoolDelete(ctx context.Context, cluster *internalv1.NVKECluster, pool *internalv1.NodePoolStatus, observedCluster *api.Cluster) (bool, error) {
	observedPool, err := r.NVKEController.FindNodePool(ctx, observedCluster.Name, string(pool.Name))
	if errors.Is(err, nvkecontroller.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("find nvke controller node pool %q for deletion: %w", pool.Name, err)
	}
	if observedPool.ClusterID != observedCluster.ID {
		return false, fmt.Errorf("node pool %q does not belong to cluster %q", pool.Name, observedCluster.Name)
	}
	pool.ID = observedPool.ID.String()
	propagateNodePoolCounts(pool, observedPool)
	if observedPool.Conditions.Deleting.Status != api.ConditionStatus("True") {
		if err := r.NVKEController.DeleteNodePool(ctx, observedPool.ID.String()); err != nil {
			return false, fmt.Errorf("delete nvke controller node pool %q: %w", pool.Name, err)
		}
	}
	target := nodePoolConditionTarget{Object: cluster, Setter: pool}
	propagateNodePoolConditions(target, observedPool)
	conditions.Set(target, metav1.Condition{
		Type:    internalv1.NVKEControllerDeletingCondition,
		Status:  metav1.ConditionTrue,
		Reason:  clusterv1.DeletingReason,
		Message: "Node pool removal is in progress",
	})
	return false, setNodePoolConditions(target)
}

func (r *NVKEClusterReconciler) ensureCluster(ctx context.Context, cluster *internalv1.NVKECluster, infra *api.InfraClusterProvider, controlPlaneTemplate string, variables map[string]any, kubernetesVersion string) (*api.Cluster, error) {
	name := ClusterRemoteName(cluster)
	observedCluster, err := r.NVKEController.FindByName(ctx, name)
	if err == nil {
		cluster.Status.ID = observedCluster.ID.String()
		desired := api.CreateClusterRequest{ControlPlaneKubernetesVersion: kubernetesVersion}
		if err := r.resolveNVKEControllerClass(ctx, cluster, controlPlaneTemplate, variables, &desired); err != nil {
			return observedCluster, fmt.Errorf("resolve control-plane update: %w", err)
		}
		currentConfig := observedCluster.ControlPlaneConfig
		if currentConfig == nil {
			currentConfig = &api.ControlPlaneConfig{}
		}
		var update api.UpdateClusterRequest
		if observedCluster.ControlPlaneKubernetesVersion != desired.ControlPlaneKubernetesVersion {
			update.ControlPlaneKubernetesVersion = &desired.ControlPlaneKubernetesVersion
		}
		var configUpdate api.UpdateClusterControlPlaneConfig
		if currentConfig.DesiredCount != desired.ControlPlaneConfig.DesiredCount {
			configUpdate.DesiredCount = &desired.ControlPlaneConfig.DesiredCount
		}
		if currentConfig.SystemReservedMemory != desired.ControlPlaneConfig.SystemReservedMemory {
			configUpdate.SystemReservedMemory = &desired.ControlPlaneConfig.SystemReservedMemory
		}
		if !apiequality.Semantic.DeepEqual(currentConfig.Infra, desired.ControlPlaneConfig.Infra) {
			configUpdate.Infra = &api.InfraControlPlaneProviderUpdate{
				BootstrapFiles:     append([]api.CloudInitFile{}, desired.ControlPlaneConfig.Infra.BootstrapFiles...),
				MachineTemplate:    desired.ControlPlaneConfig.Infra.MachineTemplate,
				PreKubeadmCommands: append([]string{}, desired.ControlPlaneConfig.Infra.PreKubeadmCommands...),
			}
		}
		if !apiequality.Semantic.DeepEqual(currentConfig.MaxSurge, desired.ControlPlaneConfig.MaxSurge) {
			configUpdate.MaxSurge = desired.ControlPlaneConfig.MaxSurge
		}
		if configUpdate != (api.UpdateClusterControlPlaneConfig{}) {
			update.ControlPlaneConfig = &configUpdate
		}
		if update == (api.UpdateClusterRequest{}) {
			return observedCluster, nil
		}
		// Recycling is initialized only on creation. Keep the
		// existing gate even when a control-plane update requires replacement.
		updatedCluster, err := r.NVKEController.Update(ctx, observedCluster.ID.String(), update)
		if err != nil {
			return observedCluster, fmt.Errorf("update nvke controller cluster %q: %w", name, err)
		}
		if updatedCluster.Name != observedCluster.Name {
			return observedCluster, fmt.Errorf("update nvke controller cluster %q: %w", name, nvkecontroller.ErrInvalidResponse)
		}
		return updatedCluster, nil
	}
	if !errors.Is(err, nvkecontroller.ErrNotFound) {
		return nil, fmt.Errorf("find nvke controller cluster %q: %w", name, err)
	}

	request, err := r.resolveNVKEControllerRequest(ctx, cluster, controlPlaneTemplate, variables, kubernetesVersion)
	if err != nil {
		conditions.Set(cluster, metav1.Condition{
			Type:    internalv1.ClusterReconciledCondition,
			Status:  metav1.ConditionFalse,
			Reason:  internalv1.ReconcileFailedReason,
			Message: err.Error(),
		})
		if _, ok := errors.AsType[*InvalidSpecError](err); ok {
			err = reconcile.TerminalError(err)
		}
		return nil, fmt.Errorf("resolve controller request: %w", err)
	}
	request.Infra = infra
	observedCluster, err = r.NVKEController.Create(ctx, request)
	if err != nil {
		conditions.Set(cluster, metav1.Condition{
			Type:    internalv1.ClusterReconciledCondition,
			Status:  metav1.ConditionFalse,
			Reason:  internalv1.ReconcileFailedReason,
			Message: err.Error(),
		})
		return nil, fmt.Errorf("create cluster: %w", err)
	}
	cluster.Status.ID = observedCluster.ID.String()
	return observedCluster, nil
}

// ClusterRemoteName returns the backing cluster name used by the service.
func ClusterRemoteName(cluster *internalv1.NVKECluster) string {
	hash := sha256.Sum256([]byte(cluster.Namespace + "/" + cluster.Name))
	suffix := fmt.Sprintf("-%x%s", hash[:4], clusterNameSuffix)
	name := strings.ReplaceAll(cluster.Name, ".", "-")
	name = name[:min(len(name), clusterNameMaxLength-len(suffix))]
	return strings.TrimRight(name, "-") + suffix
}

func (r *NVKEClusterReconciler) reconcileDelete(ctx context.Context, cluster *internalv1.NVKECluster) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(cluster, nvkeClusterFinalizer) {
		return ctrl.Result{}, nil
	}

	name := ClusterRemoteName(cluster)
	observedCluster, err := r.NVKEController.FindByName(ctx, name)
	propagateNVKEControllerConditions(cluster, observedCluster)
	if errors.Is(err, nvkecontroller.ErrNotFound) {
		controllerutil.RemoveFinalizer(cluster, nvkeClusterFinalizer)
		return ctrl.Result{}, nil
	}

	if err != nil {
		return ctrl.Result{}, fmt.Errorf("find nvke controller cluster %q for deletion: %w", name, err)
	}
	cluster.Status.ID = observedCluster.ID.String()

	if observedCluster.Conditions.Deleting.Status != api.ConditionStatus("True") {
		if err := r.NVKEController.Delete(ctx, observedCluster.ID.String()); err != nil && !errors.Is(err, nvkecontroller.ErrNotFound) {
			return ctrl.Result{}, fmt.Errorf("delete nvke controller cluster %q: %w", name, err)
		}
	}
	return ctrl.Result{RequeueAfter: r.PollInterval}, nil
}

// Cluster intent resolution combines the spec with selected configuration for reconciliation.
// NVKE controller REST API specific calls will be replaced with the CAPI objects, but this is a temporary placeholder.

// InvalidSpecError identifies a request that needs corrected configuration.
type InvalidSpecError struct{ Message string }

func (e *InvalidSpecError) Error() string { return e.Message }

func (r *NVKEClusterReconciler) resolveNVKEControllerRequest(ctx context.Context, cluster *internalv1.NVKECluster, controlPlaneTemplate string, variables map[string]any, kubernetesVersion string) (api.CreateClusterRequest, error) {
	var empty api.CreateClusterRequest
	if err := validateNVKEControllerSpec(cluster); err != nil {
		return empty, fmt.Errorf("validate cluster spec: %w", err)
	}

	var request api.CreateClusterRequest
	request.Name = ClusterRemoteName(cluster)
	if cluster.UID == "" {
		return empty, invalidNVKEControllerRequest("A persisted cluster UID is required before provisioning")
	}

	request.CniPlugin = api.CreateClusterRequestCniPluginOvnKubernetes
	request.EtcdEncrypted = true
	request.EnableCPNodeRecycling = new(true)
	request.ControlPlaneKubernetesVersion = kubernetesVersion
	if endpoint := cluster.Spec.APIServerEndpoint; endpoint != nil {
		request.ControlPlaneVIP = endpoint.Address
	}
	pod, err := nvkeControllerNetworkPrefix(cluster.Spec.ClusterNetwork.Pods.CIDRBlocks)
	if err != nil {
		return empty, fmt.Errorf("resolve pod network: %w", err)
	}

	service, err := nvkeControllerNetworkPrefix(cluster.Spec.ClusterNetwork.Services.CIDRBlocks)
	if err != nil {
		return empty, fmt.Errorf("resolve service network: %w", err)
	}

	request.Network = &api.ClusterNetworkCreateConfig{PodCIDR: pod, ServiceCIDR: service}
	if err := r.resolveNVKEControllerClass(ctx, cluster, controlPlaneTemplate, variables, &request); err != nil {
		return empty, fmt.Errorf("resolve control-plane class: %w", err)
	}
	return request, nil
}

// resolveNodePoolRequest validates a pool's desired state and builds its creation request.
// The caller supplies infrastructure after rendering the resolved node profile.
func resolveNodePoolRequest(clusterID uuid.UUID, pool *internalv1.NodePool) (api.CreateNodePoolRequest, error) {
	var request api.CreateNodePoolRequest
	if clusterID == uuid.Nil {
		return request, invalidNVKEControllerRequest("A resolved cluster ID is required before creating node pools")
	}
	if pool.Replicas == nil || *pool.Replicas < 0 {
		return request, invalidNVKEControllerRequest("Node pool replicas must be a nonnegative count")
	}
	recycleBudget, err := nodePoolRecycleBudget(pool.Rollout, *pool.Replicas)
	if err != nil {
		return request, err
	}
	request = api.CreateNodePoolRequest{
		ClusterID:                   clusterID,
		Name:                        string(pool.Name),
		DesiredNodeCount:            int(*pool.Replicas),
		NodeNamePrefix:              string(pool.Name),
		ProvisioningMonitorDisabled: new(true),
		SystemReservedMemory:        "1Gi",
	}
	if pool.Rollout != nil {
		request.RecycleBudget = &recycleBudget
	}
	if params := pool.UserParams; params != nil {
		request.NodeLabels = make(map[string]string, len(params.Labels))
		for key, value := range params.Labels {
			request.NodeLabels[key] = string(value)
		}
		request.NodeTaints = make([]api.NodeTaint, 0, len(params.Taints))
		for _, taint := range params.Taints {
			request.NodeTaints = append(request.NodeTaints, api.NodeTaint{
				Key:    string(taint.Key),
				Effect: api.NodeTaintEffect(taint.Effect),
				Value:  string(taint.Value),
			})
		}
	}
	return request, nil
}

// nodePoolRecycleBudget resolves the smallest continuous budget against desired replicas.
// Omission or zero stops selecting further nodes for recycling.
func nodePoolRecycleBudget(rollout *internalv1.Rollout, desiredReplicas int32) (int, error) {
	if rollout == nil {
		return 0, nil
	}
	strategy := rollout.Strategy
	if strategy.Type != "RollingUpdate" || len(strategy.Disruption.Budgets) == 0 {
		return 0, invalidNVKEControllerRequest("Node pool rollout requires RollingUpdate with at least one disruption budget")
	}
	recycleBudget := int64(math.MaxInt32)
	for _, budget := range strategy.Disruption.Budgets {
		numericPart := strings.TrimSuffix(budget.Nodes, "%")
		value, err := strconv.ParseUint(numericPart, 10, 31)
		if err != nil || strconv.FormatUint(value, 10) != numericPart {
			return 0, invalidNVKEControllerRequest("Node pool rollout budget nodes must be a nonnegative integer count or a percentage from 0% to 100%")
		}
		limit := int64(value)
		if strings.HasSuffix(budget.Nodes, "%") {
			if value > 100 {
				return 0, invalidNVKEControllerRequest("Node pool rollout budget percentage must be from 0% to 100%")
			}
			limit = (int64(desiredReplicas)*int64(value) + 99) / 100
		}
		recycleBudget = min(recycleBudget, limit)
	}
	return int(recycleBudget), nil
}

func invalidNVKEControllerRequest(message string) error { return &InvalidSpecError{Message: message} }

// validateNVKEControllerSpec rejects authentication configuration unsupported by the NVKE controller integration.
func validateNVKEControllerSpec(cluster *internalv1.NVKECluster) error {
	if cluster.Spec.Authentication != nil {
		return invalidNVKEControllerRequest("Custom authentication is not supported")
	}
	return nil
}

func nvkeControllerNetworkPrefix(blocks []internalv1.NetworkCIDR) (string, error) {
	if len(blocks) != 1 {
		return "", invalidNVKEControllerRequest("Exactly one IPv4 pod range and one IPv4 service range are required")
	}
	prefix, err := netip.ParsePrefix(string(blocks[0]))
	if err != nil || !prefix.Addr().Is4() {
		return "", invalidNVKEControllerRequest("Pod and service ranges must be valid IPv4 CIDRs")
	}
	// The NVKE controller remains authoritative for private ranges, overlap, size, and capacity validation.
	return prefix.Masked().String(), nil
}

// Status mapping presents provisioning observations and failures as public cluster conditions.

var nvkeClusterOwnedConditions = []string{
	clusterv1.AvailableCondition,
	internalv1.SyncedCondition,
	internalv1.ReadyCondition,
	internalv1.ControlPlaneReadyCondition,
	clusterv1.DeletingCondition,
	internalv1.NVKEControllerProvisionedCondition,
	internalv1.NVKEControllerProvisioningCondition,
	internalv1.NVKEControllerDeletingCondition,
	internalv1.NVKEControllerControlPlaneUpgradingCondition,
	internalv1.NVKEControllerCPNodesRecyclingCondition,
	internalv1.NVKEControllerUpdateFailedCondition,
	internalv1.ClusterReconciledCondition,
	internalv1.NodePoolsReconciledCondition,
	internalv1.ReleaseSupportedCondition,
}

var nvkeControllerNegativeConditionTypes = []string{
	internalv1.NVKEControllerProvisioningCondition,
	internalv1.NVKEControllerDeletingCondition,
	internalv1.NVKEControllerControlPlaneUpgradingCondition,
	internalv1.NVKEControllerCPNodesRecyclingCondition,
	internalv1.NVKEControllerUpdateFailedCondition,
}

func propagateNVKEControllerConditions(cluster *internalv1.NVKECluster, observedCluster *api.Cluster) {
	if observedCluster == nil {
		observedCluster = &api.Cluster{}
	}
	setNVKEControllerCondition(cluster, internalv1.NVKEControllerProvisionedCondition, &observedCluster.Conditions.Provisioned)
	setNVKEControllerCondition(cluster, internalv1.NVKEControllerProvisioningCondition, &observedCluster.Conditions.Provisioning)
	setNVKEControllerCondition(cluster, internalv1.NVKEControllerDeletingCondition, &observedCluster.Conditions.Deleting)
	setNVKEControllerCondition(cluster, internalv1.NVKEControllerControlPlaneUpgradingCondition, observedCluster.Conditions.ControlPlaneUpgrading)
	setNVKEControllerCondition(cluster, internalv1.NVKEControllerCPNodesRecyclingCondition, observedCluster.Conditions.CpNodesRecycling)
	setNVKEControllerCondition(cluster, internalv1.NVKEControllerUpdateFailedCondition, observedCluster.Conditions.UpdateFailed)
}

// Helper type so capi aggregation setters can work
type nodePoolConditionTarget struct {
	metav1.Object
	conditions.Setter
}

func propagateNodePoolCounts(status *internalv1.NodePoolStatus, observedPool *api.NodePool) {
	status.Replicas = nodePoolReplicaCount(observedPool.ObservedNodeCount)
	status.ReadyReplicas = nodePoolReplicaCount(observedPool.ReadyNodeCount)
	status.UpdatedReplicas = nodePoolReplicaCount(observedPool.UpdatedNodeCount)
}

func nodePoolReplicaCount(count *int) *int32 {
	if count == nil || *count < 0 || *count > math.MaxInt32 {
		return nil
	}
	return new(int32(*count))
}

func propagateNodePoolConditions(pool conditions.Setter, observedPool *api.NodePool) {
	setNVKEControllerCondition(pool, internalv1.NVKEControllerProvisionedCondition, &observedPool.Conditions.Provisioned)
	setNVKEControllerCondition(pool, internalv1.NVKEControllerProvisioningCondition, &observedPool.Conditions.Provisioning)
	setNVKEControllerCondition(pool, internalv1.NVKEControllerDeletingCondition, &observedPool.Conditions.Deleting)
}

func setNVKEControllerCondition(target conditions.Setter, conditionType string, child *api.Condition) {
	if child == nil {
		conditions.Set(target, metav1.Condition{
			Type:   conditionType,
			Status: metav1.ConditionUnknown,
			Reason: internalv1.NotYetReportedReason,
		})
		return
	}
	status := metav1.ConditionStatus(child.Status)
	reason := internalv1.ReportedReason
	switch status {
	case metav1.ConditionTrue, metav1.ConditionFalse, metav1.ConditionUnknown:
	default:
		status = metav1.ConditionUnknown
		reason = internalv1.NotYetReportedReason
	}
	condition := metav1.Condition{
		Type:               conditionType,
		Status:             status,
		LastTransitionTime: metav1.NewTime(child.LastTransitionTime),
		Reason:             reason,
		Message:            child.Message,
	}
	// Suppress healthy source messages so CAPI summaries only report problems.
	priority := conditions.GetDefaultMergePriorityFunc(nvkeControllerNegativeConditionTypes...)
	if priority(condition) == conditions.InfoMergePriority {
		condition.Message = ""
	}
	conditions.Set(target, condition)
}

func setNodePoolConditions(pool conditions.Setter) error {
	if err := conditions.SetSummaryCondition(
		pool,
		pool,
		internalv1.ReadyCondition,
		conditions.ForConditionTypes{
			internalv1.NVKEControllerProvisionedCondition,
			internalv1.NVKEControllerProvisioningCondition,
			internalv1.NVKEControllerDeletingCondition,
		},
		conditions.NegativePolarityConditionTypes(nvkeControllerNegativeConditionTypes),
		conditions.CustomMergeStrategy{
			MergeStrategy: conditions.DefaultMergeStrategy(
				conditions.GetPriorityFunc(conditions.GetDefaultMergePriorityFunc(nvkeControllerNegativeConditionTypes...)),
				conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
					clusterv1.NotReadyReason,
					clusterv1.ReadyUnknownReason,
					clusterv1.ReadyReason,
				)),
			),
		},
	); err != nil {
		return fmt.Errorf("summarize node pool Ready condition: %w", err)
	}
	return nil
}

func setNVKEClusterConditions(cluster *internalv1.NVKECluster) error {
	if cluster.DeletionTimestamp.IsZero() {
		conditions.Set(cluster, metav1.Condition{
			Type:   clusterv1.DeletingCondition,
			Status: metav1.ConditionFalse,
			Reason: clusterv1.NotDeletingReason,
		})
	} else {
		conditions.Set(cluster, metav1.Condition{
			Type:    clusterv1.DeletingCondition,
			Status:  metav1.ConditionTrue,
			Reason:  clusterv1.DeletingReason,
			Message: "Cluster deletion is in progress",
		})
	}

	if err := conditions.SetSummaryCondition(
		cluster,
		cluster,
		internalv1.ControlPlaneReadyCondition,
		conditions.ForConditionTypes{
			internalv1.NVKEControllerProvisionedCondition,
			internalv1.NVKEControllerProvisioningCondition,
			internalv1.NVKEControllerDeletingCondition,
		},
		conditions.NegativePolarityConditionTypes(nvkeControllerNegativeConditionTypes),
		conditions.CustomMergeStrategy{
			MergeStrategy: conditions.DefaultMergeStrategy(
				conditions.GetPriorityFunc(conditions.GetDefaultMergePriorityFunc(nvkeControllerNegativeConditionTypes...)),
				conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
					clusterv1.NotReadyReason,
					clusterv1.ReadyUnknownReason,
					clusterv1.ReadyReason,
				)),
			),
		},
	); err != nil {
		return fmt.Errorf("summarize NVKECluster ControlPlaneReady condition: %w", err)
	}
	if err := conditions.SetSummaryCondition(
		cluster,
		cluster,
		internalv1.SyncedCondition,
		conditions.ForConditionTypes{internalv1.ClusterReconciledCondition, internalv1.NodePoolsReconciledCondition},
		conditions.CustomMergeStrategy{
			MergeStrategy: conditions.DefaultMergeStrategy(
				conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
					internalv1.NotSyncedReason,
					internalv1.SyncUnknownReason,
					internalv1.SyncedReason,
				)),
			),
		},
	); err != nil {
		return fmt.Errorf("summarize NVKECluster Synced condition: %w", err)
	}
	if err := conditions.SetSummaryCondition(
		cluster,
		cluster,
		clusterv1.AvailableCondition,
		conditions.ForConditionTypes{internalv1.ControlPlaneReadyCondition},
		conditions.CustomMergeStrategy{
			MergeStrategy: conditions.DefaultMergeStrategy(
				conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
					clusterv1.NotAvailableReason,
					clusterv1.AvailableUnknownReason,
					clusterv1.AvailableReason,
				)),
			),
		},
	); err != nil {
		return fmt.Errorf("summarize NVKECluster Available condition: %w", err)
	}
	if err := conditions.SetSummaryCondition(
		cluster,
		cluster,
		internalv1.ReadyCondition,
		conditions.ForConditionTypes{
			clusterv1.AvailableCondition,
			internalv1.SyncedCondition,
			clusterv1.DeletingCondition,
		},
		conditions.NegativePolarityConditionTypes{clusterv1.DeletingCondition},
		conditions.CustomMergeStrategy{
			MergeStrategy: conditions.DefaultMergeStrategy(
				conditions.GetPriorityFunc(conditions.GetDefaultMergePriorityFunc(clusterv1.DeletingCondition)),
				conditions.ComputeReasonFunc(conditions.GetDefaultComputeMergeReasonFunc(
					clusterv1.NotReadyReason,
					clusterv1.ReadyUnknownReason,
					clusterv1.ReadyReason,
				)),
			),
		},
	); err != nil {
		return fmt.Errorf("summarize NVKECluster Ready condition: %w", err)
	}
	return nil
}

func (r *NVKEClusterReconciler) resolveNVKEControllerClass(ctx context.Context, cluster *internalv1.NVKECluster, controlPlaneTemplate string, variables map[string]any, request *api.CreateClusterRequest) error {
	name := cluster.Spec.ControlPlaneClass
	var class internalv1.ControlPlaneClass
	if err := r.Get(ctx, client.ObjectKey{Name: string(name)}, &class); err != nil {
		return fmt.Errorf("get ControlPlaneClass %q: %w", name, err)
	}
	config := class.Spec.ControlPlane
	if config.Replicas == nil || *config.Replicas < 1 {
		return invalidNVKEControllerRequest(fmt.Sprintf("ControlPlaneClass %q must specify at least one replica", name))
	}
	controlPlaneVariables := infraTemplateVariables(cluster, nil, variables)
	if len(config.InstanceTypePreferences) > 0 {
		controlPlaneVariables["InstanceType"] = config.InstanceTypePreferences[0]
	}
	var infra api.InfraControlPlaneProvider
	if err := renderInfraTemplate(controlPlaneTemplateKey, controlPlaneTemplate, controlPlaneVariables, &infra); err != nil {
		return err
	}
	if len(infra.MachineTemplate) == 0 {
		return fmt.Errorf("%s must contain a machineTemplate manifest", controlPlaneTemplateKey)
	}
	request.ControlPlaneConfig = &api.CreateClusterControlPlaneConfig{
		DesiredCount:                int(*config.Replicas),
		ProvisioningMonitorDisabled: new(false),
		Infra:                       &infra,
		MaxSurge:                    new(int(class.Spec.Rollout.Strategy.RollingUpdate.MaxSurge)),
		SystemReservedMemory:        config.SystemReservedMemory,
	}
	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *NVKEClusterReconciler) SetupWithManager(mgr ctrl.Manager, wrappers ...func(reconcile.Reconciler) reconcile.Reconciler) error {
	if r.PollInterval <= 0 {
		r.PollInterval = defaultPollInterval
	}
	var reconciler reconcile.Reconciler = r
	for _, wrap := range wrappers {
		reconciler = wrap(reconciler)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&internalv1.NVKECluster{}).
		Named("nvkecluster").
		Complete(reconciler)
}
