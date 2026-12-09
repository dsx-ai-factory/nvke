// SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	internalv1 "github.com/dsx-ai-factory/nvke/controller/k8s-apis/v1"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/machinerelease"
)

type releaseService struct {
	k8sReader ctrlclient.Reader
	logger    *slog.Logger
}

// NewReleaseService creates a new release service backed by the releases.
func NewReleaseService(logger *slog.Logger, k8sReader ctrlclient.Reader) *releaseService {
	return &releaseService{
		k8sReader: k8sReader,
		logger:    logger,
	}
}

// ListReleases returns the names of the releases that can be selected for new
// clusters and node pools.
func (s *releaseService) ListReleases(
	ctx context.Context,
	req api.ListReleasesRequestObject,
) (api.ListReleasesResponseObject, error) {
	if s.k8sReader == nil {
		return nil, errors.New("release reader is not configured")
	}

	var releases internalv1.ClusterReleaseList
	if err := s.k8sReader.List(ctx, &releases); err != nil {
		return nil, fmt.Errorf("failed to list ClusterReleases: %w", err)
	}
	names := make([]string, 0, len(releases.Items))
	for i := range releases.Items {
		if !releases.Items[i].Spec.Lifecycle.Deprecated {
			names = append(names, releases.Items[i].Name)
		}
	}
	slices.Sort(names)

	releaseList := make([]api.Release, 0, len(names))
	for _, name := range names {
		releaseList = append(releaseList, api.Release{Name: name})
	}

	return api.ListReleases200JSONResponse{Releases: releaseList}, nil
}

// validateClusterReleaseSelectable rejects selecting a ClusterRelease for the
// control plane when it is not installed or is deprecated.
func validateClusterReleaseSelectable(ctx context.Context, reader ctrlclient.Reader, name string) error {
	if reader == nil || name == "" {
		return nil
	}
	release, err := machinerelease.GetClusterRelease(ctx, reader, name)
	if err != nil {
		return releaseLookupError(name, err)
	}
	return deprecatedReleaseError(name, release.Spec.Lifecycle.Deprecated)
}

// validateNodePoolRelease rejects selecting a NodePoolRelease for a worker pool
// when it is not installed, is deprecated, or installs a fixed Kubernetes
// version the control plane does not allow. currentVersion is the version the
// pool runs now; a new pool gets the cluster's version.
func validateNodePoolRelease(ctx context.Context, reader ctrlclient.Reader, name string, cluster db.Cluster, currentVersion string) error {
	if reader == nil || name == "" {
		return nil
	}
	release, err := getSelectableNodePoolRelease(ctx, reader, name)
	if err != nil {
		return err
	}
	return validateNodePoolReleaseKubernetesVersion(release, cluster, currentVersion)
}

// getSelectableNodePoolRelease returns the named NodePoolRelease, or an error
// when it is not installed or is deprecated.
func getSelectableNodePoolRelease(ctx context.Context, reader ctrlclient.Reader, name string) (*internalv1.NodePoolRelease, error) {
	release, err := machinerelease.GetNodePoolRelease(ctx, reader, name)
	if err != nil {
		return nil, releaseLookupError(name, err)
	}
	if err := deprecatedReleaseError(name, release.Spec.Lifecycle.Deprecated); err != nil {
		return nil, err
	}
	return release, nil
}

// validateNodePoolReleaseKubernetesVersion applies the node pool version skew
// rule to a release that installs a fixed Kubernetes version: such a release
// keeps installing its own version, whatever the pool and the control plane
// record. A release that takes the version from the controller, or does not
// declare a version, has nothing to check. currentVersion is the version the pool runs now; a new pool gets the cluster's version.
func validateNodePoolReleaseKubernetesVersion(release *internalv1.NodePoolRelease, cluster db.Cluster, currentVersion string) error {
	if release == nil {
		return nil
	}
	version, injected, err := machinerelease.ParseKubernetesVersionAnnotations(release)
	if err != nil || injected {
		// Only a release that declares a fixed version is checked. Provisioning
		// does not read these annotations, so a release without them stays selectable.
		return nil
	}
	if err := validateNodePoolKubernetesVersion(cluster, currentVersion, version); err != nil {
		return newBadRequestErrorf("release %q installs Kubernetes %s: %s", release.GetName(), version, err)
	}
	return nil
}

// createNodePoolRelease returns the NodePoolRelease a node pool create
// selects, after rejecting one that is not installed or is deprecated. ok is
// false when the request selects no release or there is no reader.
func (s *nodePoolService) createNodePoolRelease(ctx context.Context, req *api.CreateNodePoolRequest) (*internalv1.NodePoolRelease, bool, error) {
	if req.Nico == nil || s.releaseReader == nil || req.Nico.Release == "" {
		return nil, false, nil
	}
	release, err := getSelectableNodePoolRelease(ctx, s.releaseReader, req.Nico.Release)
	if err != nil {
		return nil, false, err
	}
	return release, true, nil
}

// validateUpdateNodePoolRelease rejects switching a node pool to a
// NodePoolRelease that is not installed, is deprecated, or installs a fixed
// Kubernetes version the cluster's control plane does not allow. Resending the
// release the pool already has passes, so a pool on such a release stays patchable.
func (s *nodePoolService) validateUpdateNodePoolRelease(ctx context.Context, cluster db.Cluster, nodePool db.NodePool, req *api.UpdateNodePoolRequest) error {
	if req.Nico == nil || req.Nico.Release == nil {
		return nil
	}
	if nodePool.Nico != nil && nodePool.Nico.Release == *req.Nico.Release {
		return nil
	}
	return validateNodePoolRelease(ctx, s.releaseReader, *req.Nico.Release, cluster, nodePool.KubernetesVersion)
}

// validateCreateClusterReleases rejects a cluster create that selects a release
// that is not installed or is deprecated, for its control plane or for any of
// its initial node pools, and an initial node pool release that installs a
// fixed Kubernetes version newer than the requested control plane version.
func (s *clusterService) validateCreateClusterReleases(ctx context.Context, req *api.CreateClusterRequest) error {
	if req.Nico == nil {
		return nil
	}
	if req.ControlPlaneConfig != nil && req.ControlPlaneConfig.Nico != nil {
		if err := validateClusterReleaseSelectable(ctx, s.releaseReader, req.ControlPlaneConfig.Nico.Release); err != nil {
			return err
		}
	}
	if req.NodePools == nil {
		return nil
	}
	cluster := db.Cluster{KubernetesVersion: req.ControlPlaneKubernetesVersion}
	for _, nodePool := range *req.NodePools {
		if nodePool.Nico == nil {
			continue
		}
		if err := validateNodePoolRelease(ctx, s.releaseReader, nodePool.Nico.Release, cluster, cluster.KubernetesVersion); err != nil {
			return err
		}
	}
	return nil
}

// validateControlPlaneReleaseChange rejects switching the control plane to a
// ClusterRelease that is not installed or is deprecated. Resending the current
// release passes.
func (s *clusterService) validateControlPlaneReleaseChange(ctx context.Context, current string, requested *string) error {
	if requested == nil || *requested == current {
		return nil
	}
	return validateClusterReleaseSelectable(ctx, s.releaseReader, *requested)
}

func releaseLookupError(name string, err error) error {
	if errors.Is(err, machinerelease.ErrInvalidRelease) {
		return newBadRequestErrorf("release %q is not installed", name)
	}
	return fmt.Errorf("checking release %q: %w", name, err)
}

func deprecatedReleaseError(name string, deprecated bool) error {
	if !deprecated {
		return nil
	}
	return newBadRequestErrorf("release %q is deprecated and cannot be selected", name)
}
