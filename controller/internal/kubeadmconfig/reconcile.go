// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	kubeadmConfigNamespace = "kube-system"
	kubeadmConfigName      = "kubeadm-config"
	// clusterConfigKey is the kubeadm-config ConfigMap data key holding the
	// ClusterConfiguration YAML that kubeadm re-renders the control plane from.
	clusterConfigKey = "ClusterConfiguration"

	// ConfigurationAnnotation names the control-plane snapshot whose arguments
	// last rewrote kubeadm-config. Nothing reads it: it makes every rewrite change
	// the ConfigMap, even one that leaves the arguments as they are, so a
	// concurrent write from another snapshot fails its resourceVersion check.
	ConfigurationAnnotation = "nvke.nvidia.com/control-plane-configuration"
)

// EnsureOIDCInClusterConfiguration reads kube-system/kubeadm-config via c, merges
// the OIDC apiserver settings into its ClusterConfiguration, and writes it back
// only when the merge changed something. It is idempotent: a cluster already
// carrying the settings is a no-op (changed=false).
//
// No kubeadm-config-validate gate: greenfield renders the byte-identical
// extraArg+volume via typed structs with no validate (init.go), so parity needs
// none.
func EnsureOIDCInClusterConfiguration(ctx context.Context, c client.Client) (bool, error) {
	return reconcileClusterConfiguration(ctx, c, "merging OIDC", MergeOIDCIntoClusterConfiguration, false)
}

// ValidateEncryptionInClusterConfiguration verifies that the persisted kubeadm
// ClusterConfiguration can be reconciled to the same API encryption settings
// emitted for greenfield clusters, without writing the ConfigMap.
func ValidateEncryptionInClusterConfiguration(ctx context.Context, c client.Client) error {
	_, err := reconcileClusterConfiguration(ctx, c, "validating API encryption", MergeEncryptionIntoClusterConfiguration, true)
	return err
}

// EnsureEncryptionInClusterConfiguration reconciles the persisted kubeadm
// ClusterConfiguration to the same API encryption settings emitted for
// greenfield clusters.
func EnsureEncryptionInClusterConfiguration(ctx context.Context, c client.Client) (bool, error) {
	return reconcileClusterConfiguration(ctx, c, "merging API encryption", MergeEncryptionIntoClusterConfiguration, false)
}

// EtcdQuotaInClusterConfiguration reads quota-backend-bytes from the persisted
// kubeadm ClusterConfiguration without changing the ConfigMap.
func EtcdQuotaInClusterConfiguration(ctx context.Context, c client.Client) (string, error) {
	_, raw, err := getClusterConfiguration(ctx, c)
	if err != nil {
		return "", err
	}
	quota, err := EtcdQuotaFromClusterConfiguration(raw)
	if err != nil {
		return "", fmt.Errorf("reading local etcd quota from ClusterConfiguration: %w", err)
	}
	return quota, nil
}

// WriteGuard reports whether a kubeadm-config write may still go ahead. It runs
// after kubeadm-config is read and just before it is written, so a change that
// lands after it makes the write fail its resourceVersion check. When it says
// no, nothing is written.
type WriteGuard func(ctx context.Context) (bool, error)

// EnsureKubernetesVersionInClusterConfiguration updates kubernetesVersion in
// the persisted kubeadm ClusterConfiguration only when it differs from version,
// and while guard, if set, allows it.
func EnsureKubernetesVersionInClusterConfiguration(ctx context.Context, c client.Client, version string, guard WriteGuard) (bool, error) {
	return reconcileGuardedClusterConfiguration(
		ctx,
		c,
		"updating Kubernetes version",
		func(raw []byte) ([]byte, bool, error) {
			return SetKubernetesVersionInClusterConfiguration(raw, version)
		},
		guard,
		"",
	)
}

// EnsureBootstrapDefragInClusterConfiguration reconciles the persisted kubeadm
// ClusterConfiguration to the etcd settings emitted for greenfield clusters, so
// that the next control-plane node to join comes back carrying them.
//
// Run this after EnsureKubernetesVersionInClusterConfiguration, never before.
// A cluster that pins no etcd image has its threshold gated on the
// kubernetesVersion recorded in the document, so on an upgrade into 1.34 the
// two have to land in that order or the threshold waits for the following
// upgrade to notice it is eligible.
func EnsureBootstrapDefragInClusterConfiguration(ctx context.Context, c client.Client) (bool, error) {
	return reconcileClusterConfiguration(ctx, c, "merging etcd defragmentation settings", MergeBootstrapDefragIntoClusterConfiguration, false)
}

// EnsureOperatorExtraArgsInClusterConfiguration rewrites the operator's
// arguments in the persisted kubeadm ClusterConfiguration, as
// SetOperatorExtraArgsInClusterConfiguration describes, while guard, if set,
// allows it, and records configurationID in ConfigurationAnnotation. Run it
// after EnsureKubernetesVersionInClusterConfiguration, so the gates NVKE sets
// match the version the next node joins at. It reports whether the arguments
// changed.
func EnsureOperatorExtraArgsInClusterConfiguration(
	ctx context.Context,
	c client.Client,
	kubernetesVersion string,
	args ExtraArgs,
	previous []ExtraArgs,
	guard WriteGuard,
	configurationID string,
) (bool, error) {
	return reconcileGuardedClusterConfiguration(
		ctx,
		c,
		"rewriting operator extraArgs",
		func(raw []byte) ([]byte, bool, error) {
			return SetOperatorExtraArgsInClusterConfiguration(raw, kubernetesVersion, args, previous)
		},
		guard,
		configurationID,
	)
}

type clusterConfigurationMutation func([]byte) ([]byte, bool, error)

// reconcileGuardedClusterConfiguration is reconcileClusterConfiguration with a
// guard and a fence. guard, if set, runs after kubeadm-config is read and before
// it is written, and when it says no, nothing is written. fence, if set, is
// recorded in ConfigurationAnnotation, so the ConfigMap is written even when the
// mutation changes nothing. It reports whether the mutation changed anything.
func reconcileGuardedClusterConfiguration(
	ctx context.Context,
	c client.Client,
	operation string,
	mutation clusterConfigurationMutation,
	guard WriteGuard,
	fence string,
) (bool, error) {
	cm, raw, err := getClusterConfiguration(ctx, c)
	if err != nil {
		return false, err
	}

	merged, changed, err := mutation(raw)
	if err != nil {
		return false, fmt.Errorf("%s in ClusterConfiguration: %w", operation, err)
	}
	fenceChanged := fence != "" && cm.Annotations[ConfigurationAnnotation] != fence
	if !changed && !fenceChanged {
		return false, nil
	}
	if guard != nil {
		ok, err := guard(ctx)
		if err != nil {
			return false, fmt.Errorf("checking before %s: %w", operation, err)
		}
		if !ok {
			return false, nil
		}
	}

	if changed {
		cm.Data[clusterConfigKey] = string(merged)
	}
	if fenceChanged {
		if cm.Annotations == nil {
			cm.Annotations = map[string]string{}
		}
		cm.Annotations[ConfigurationAnnotation] = fence
	}
	if err = c.Update(ctx, cm); err != nil {
		return false, fmt.Errorf("updating %s/%s: %w", kubeadmConfigNamespace, kubeadmConfigName, err)
	}
	return changed, nil
}

func reconcileClusterConfiguration(
	ctx context.Context,
	c client.Client,
	operation string,
	mutation clusterConfigurationMutation,
	validateOnly bool,
) (bool, error) {
	cm, raw, err := getClusterConfiguration(ctx, c)
	if err != nil {
		return false, err
	}

	merged, changed, err := mutation(raw)
	if err != nil {
		return false, fmt.Errorf("%s in ClusterConfiguration: %w", operation, err)
	}
	if !changed || validateOnly {
		return changed, nil
	}

	cm.Data[clusterConfigKey] = string(merged)
	if err = c.Update(ctx, cm); err != nil {
		return false, fmt.Errorf("updating %s/%s: %w", kubeadmConfigNamespace, kubeadmConfigName, err)
	}
	return true, nil
}

func getClusterConfiguration(ctx context.Context, c client.Client) (*corev1.ConfigMap, []byte, error) {
	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: kubeadmConfigNamespace, Name: kubeadmConfigName}
	if err := c.Get(ctx, key, &cm); err != nil {
		return nil, nil, fmt.Errorf("getting %s/%s: %w", kubeadmConfigNamespace, kubeadmConfigName, err)
	}

	raw, ok := cm.Data[clusterConfigKey]
	if !ok || raw == "" {
		return nil, nil, fmt.Errorf("%s/%s has an empty or missing %s data key", kubeadmConfigNamespace, kubeadmConfigName, clusterConfigKey)
	}
	return &cm, []byte(raw), nil
}
