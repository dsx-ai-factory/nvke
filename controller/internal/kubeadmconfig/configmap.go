// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	kubeadmv1beta3 "github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig/thirdparty/kubeadmtypes/v1beta3"
	kubeadmv1beta4 "github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig/thirdparty/kubeadmtypes/v1beta4"
)

const (
	// OIDCAuthConfigPath is the on-node path of the apiserver AuthenticationConfiguration
	// file. The greenfield path sets it via apiServer.extraArgs["authentication-config"];
	// the brownfield write-back mirrors the same value into the persisted kubeadm-config.
	OIDCAuthConfigPath = defaultOIDCAuthConfigPath

	// AuthConfigFlagName is the kube-apiserver flag (no leading dashes) that
	// points at the AuthenticationConfiguration file. It is the single source of
	// truth for the flag name across the greenfield renderer, the brownfield
	// write-back, and the on-node rollout operation, so all three converge on one
	// manifest.
	AuthConfigFlagName = "authentication-config"
	// AuthConfigVolumeName is the static-pod volume/volumeMount name for the
	// auth-config directory. Shared for the same convergence reason as
	// AuthConfigFlagName.
	AuthConfigVolumeName = "oidc-auth-config"

	encryptionProviderConfigFlagName       = "encryption-provider-config"
	encryptionProviderConfigReloadFlagName = "encryption-provider-config-automatic-reload"
	encryptionConfigVolumeName             = "enc"
	etcdQuotaBackendBytesFlagName          = "quota-backend-bytes"
	etcdCompactionIntervalFlagName         = "etcd-compaction-interval"

	// etcdBootstrapDefragThresholdFlagName is the stable spelling, which etcd
	// only accepts from 3.6 (Kubernetes 1.34). etcd 3.5 took it as
	// --experimental-bootstrap-defrag-threshold-megabytes and rejects this one
	// with an unknown-flag exit, so a member that receives it too early
	// crashloops instead of ignoring it. supportsBootstrapDefrag is what keeps
	// that from happening, on both the greenfield and the write-back path.
	etcdBootstrapDefragThresholdFlagName = "bootstrap-defrag-threshold-megabytes"
)

// MergeOIDCIntoClusterConfiguration takes the kubeadm ClusterConfiguration YAML
// document held in kube-system/kubeadm-config and returns it augmented with the
// OIDC apiserver settings the greenfield path applies: the authentication-config
// extraArg and the oidc-auth-config extraVolume.
//
// It decodes into the kubeadm struct matching the document's apiVersion (v1beta3
// or v1beta4), sets the arg and volume, and re-marshals — so the emitted
// extraArgs shape always matches the apiVersion (a v1beta3 map or a v1beta4
// list), which a later `kubeadm upgrade`/join re-render requires. The merge is
// idempotent and byte-stable: re-running it on its own output yields identical
// bytes and reports changed=false, so the caller can skip the ConfigMap write.
//
// The typed round-trip drops any field absent from the vendored kubeadm types;
// that is safe here because kubeadm authors this ConfigMap in one of the two
// supported versions, whose full ClusterConfiguration is mirrored under
// thirdparty/kubeadmtypes.
//
// Returns an error for malformed YAML, an unexpected document kind, or an
// unsupported apiVersion.
func MergeOIDCIntoClusterConfiguration(clusterConfigYAML []byte) ([]byte, bool, error) {
	apiVersion, err := clusterConfigurationAPIVersion(clusterConfigYAML)
	if err != nil {
		return nil, false, err
	}

	switch apiVersion {
	case kubeadmv1beta3.APIVersion:
		return mergeOIDCV1beta3(clusterConfigYAML)
	case kubeadmv1beta4.APIVersion:
		return mergeOIDCV1beta4(clusterConfigYAML)
	default:
		panic("clusterConfigurationAPIVersion returned an unsupported apiVersion")
	}
}

func clusterConfigurationAPIVersion(clusterConfigYAML []byte) (string, error) {
	var meta metav1.TypeMeta
	if err := yaml.Unmarshal(clusterConfigYAML, &meta); err != nil {
		return "", fmt.Errorf("parsing ClusterConfiguration YAML: %w", err)
	}
	// The kubeadm apiVersion group is shared by ClusterConfiguration,
	// InitConfiguration, and JoinConfiguration, so gate on Kind too: a document of
	// another kind would otherwise pass the version switch and be silently
	// truncated by the typed round-trip instead of failing fast.
	if meta.Kind != kubeadmv1beta3.ClusterConfigurationKind {
		return "", fmt.Errorf("unsupported kubeadm document kind %q (want %q)",
			meta.Kind, kubeadmv1beta3.ClusterConfigurationKind)
	}
	switch meta.APIVersion {
	case kubeadmv1beta3.APIVersion, kubeadmv1beta4.APIVersion:
		return meta.APIVersion, nil
	default:
		return "", fmt.Errorf("unsupported kubeadm ClusterConfiguration apiVersion %q (want %s or %s)",
			meta.APIVersion, kubeadmv1beta3.APIVersion, kubeadmv1beta4.APIVersion)
	}
}

// mergeOIDCV1beta3 applies the OIDC arg (map-shaped extraArgs) and volume to a
// v1beta3 ClusterConfiguration.
func mergeOIDCV1beta3(clusterConfigYAML []byte) ([]byte, bool, error) {
	var cc kubeadmv1beta3.ClusterConfiguration
	if err := yaml.Unmarshal(clusterConfigYAML, &cc); err != nil {
		return nil, false, fmt.Errorf("parsing v1beta3 ClusterConfiguration: %w", err)
	}

	args, argChanged := setArgV1beta3(cc.APIServer.ExtraArgs, AuthConfigFlagName, OIDCAuthConfigPath)
	cc.APIServer.ExtraArgs = args

	vols, volChanged := upsertVolumeV1beta3(cc.APIServer.ExtraVolumes, authenticationConfigVolume())
	cc.APIServer.ExtraVolumes = vols

	return marshalMerged(cc, argChanged || volChanged)
}

// mergeOIDCV1beta4 applies the OIDC arg (list-shaped extraArgs) and volume to a
// v1beta4 ClusterConfiguration.
func mergeOIDCV1beta4(clusterConfigYAML []byte) ([]byte, bool, error) {
	var cc kubeadmv1beta4.ClusterConfiguration
	if err := yaml.Unmarshal(clusterConfigYAML, &cc); err != nil {
		return nil, false, fmt.Errorf("parsing v1beta4 ClusterConfiguration: %w", err)
	}

	args, argChanged := upsertArgV1beta4(cc.APIServer.ExtraArgs, AuthConfigFlagName, OIDCAuthConfigPath)
	cc.APIServer.ExtraArgs = args

	vols, volChanged := upsertVolumeV1beta4(cc.APIServer.ExtraVolumes, authenticationConfigVolumeV1beta4())
	cc.APIServer.ExtraVolumes = vols

	return marshalMerged(cc, argChanged || volChanged)
}

// MergeBootstrapDefragIntoClusterConfiguration returns the kubeadm
// ClusterConfiguration carrying the two etcd settings the greenfield renderer
// emits: kube-apiserver's pinned --etcd-compaction-interval, and the local
// etcd member's bootstrap-defrag threshold.
//
// This is what turns control-plane recycling into a migration. A joining
// control-plane node renders its etcd manifest from this ConfigMap, so without
// the merge a recycled node on an existing cluster comes back exactly as
// unmigrated as it left, however many times it is replaced.
//
// The threshold is gated on the document's own contents rather than on a value
// passed in, so the flag cannot be written for an etcd that would reject it and
// crashloop. The gate reads this document's etcd imageTag when it has one and
// falls back to its kubernetesVersion when it does not, because an operator may
// pin an etcd that the Kubernetes version would not imply. A caller changing the
// version must set it before calling this; see
// EnsureBootstrapDefragInClusterConfiguration.
//
// A cluster with external etcd has no local member to configure and gets the
// apiserver flag alone.
func MergeBootstrapDefragIntoClusterConfiguration(clusterConfigYAML []byte) ([]byte, bool, error) {
	apiVersion, err := clusterConfigurationAPIVersion(clusterConfigYAML)
	if err != nil {
		return nil, false, err
	}

	switch apiVersion {
	case kubeadmv1beta3.APIVersion:
		var cc kubeadmv1beta3.ClusterConfiguration
		if err := yaml.Unmarshal(clusterConfigYAML, &cc); err != nil {
			return nil, false, fmt.Errorf("parsing v1beta3 ClusterConfiguration: %w", err)
		}

		args, intervalChanged := setArgV1beta3(cc.APIServer.ExtraArgs, etcdCompactionIntervalFlagName, defaultEtcdCompactionInterval)
		cc.APIServer.ExtraArgs = args

		thresholdChanged := false
		if cc.Etcd.Local != nil && supportsBootstrapDefrag(cc.KubernetesVersion, cc.Etcd.Local.ImageTag) {
			etcdArgs, changed := setArgV1beta3(
				cc.Etcd.Local.ExtraArgs,
				etcdBootstrapDefragThresholdFlagName,
				defaultBootstrapDefragThresholdMegabytes,
			)
			cc.Etcd.Local.ExtraArgs = etcdArgs
			thresholdChanged = changed
		}

		return marshalMerged(cc, intervalChanged || thresholdChanged)
	case kubeadmv1beta4.APIVersion:
		var cc kubeadmv1beta4.ClusterConfiguration
		if err := yaml.Unmarshal(clusterConfigYAML, &cc); err != nil {
			return nil, false, fmt.Errorf("parsing v1beta4 ClusterConfiguration: %w", err)
		}

		args, intervalChanged := upsertArgV1beta4(cc.APIServer.ExtraArgs, etcdCompactionIntervalFlagName, defaultEtcdCompactionInterval)
		cc.APIServer.ExtraArgs = args

		thresholdChanged := false
		if cc.Etcd.Local != nil && supportsBootstrapDefrag(cc.KubernetesVersion, cc.Etcd.Local.ImageTag) {
			etcdArgs, changed := upsertArgV1beta4(
				cc.Etcd.Local.ExtraArgs,
				etcdBootstrapDefragThresholdFlagName,
				defaultBootstrapDefragThresholdMegabytes,
			)
			cc.Etcd.Local.ExtraArgs = etcdArgs
			thresholdChanged = changed
		}

		return marshalMerged(cc, intervalChanged || thresholdChanged)
	default:
		panic("clusterConfigurationAPIVersion returned an unsupported apiVersion")
	}
}

// MergeEncryptionIntoClusterConfiguration returns the kubeadm
// ClusterConfiguration with the same API encryption flags and volume used by
// the greenfield kubeadm renderer. Both supported kubeadm API shapes are
// preserved, and a configuration already at the desired state is a no-op.
func MergeEncryptionIntoClusterConfiguration(clusterConfigYAML []byte) ([]byte, bool, error) {
	apiVersion, err := clusterConfigurationAPIVersion(clusterConfigYAML)
	if err != nil {
		return nil, false, err
	}

	switch apiVersion {
	case kubeadmv1beta3.APIVersion:
		var cc kubeadmv1beta3.ClusterConfiguration
		if err := yaml.Unmarshal(clusterConfigYAML, &cc); err != nil {
			return nil, false, fmt.Errorf("parsing v1beta3 ClusterConfiguration: %w", err)
		}

		configPath, automaticReload := encryptionExtraArgs()
		args, configChanged := setArgV1beta3(
			cc.APIServer.ExtraArgs,
			encryptionProviderConfigFlagName,
			configPath,
		)
		args, reloadChanged := setArgV1beta3(
			args,
			encryptionProviderConfigReloadFlagName,
			automaticReload,
		)
		cc.APIServer.ExtraArgs = args
		volumes, volumeChanged := upsertVolumeV1beta3(cc.APIServer.ExtraVolumes, encryptionVolume())
		cc.APIServer.ExtraVolumes = volumes

		return marshalMerged(cc, configChanged || reloadChanged || volumeChanged)
	case kubeadmv1beta4.APIVersion:
		var cc kubeadmv1beta4.ClusterConfiguration
		if err := yaml.Unmarshal(clusterConfigYAML, &cc); err != nil {
			return nil, false, fmt.Errorf("parsing v1beta4 ClusterConfiguration: %w", err)
		}

		configPath, automaticReload := encryptionExtraArgs()
		args, configChanged := upsertArgV1beta4(
			cc.APIServer.ExtraArgs,
			encryptionProviderConfigFlagName,
			configPath,
		)
		args, reloadChanged := upsertArgV1beta4(
			args,
			encryptionProviderConfigReloadFlagName,
			automaticReload,
		)
		cc.APIServer.ExtraArgs = args
		volumes, volumeChanged := upsertVolumeV1beta4(cc.APIServer.ExtraVolumes, encryptionVolumeV1beta4())
		cc.APIServer.ExtraVolumes = volumes

		return marshalMerged(cc, configChanged || reloadChanged || volumeChanged)
	default:
		panic("clusterConfigurationAPIVersion returned an unsupported apiVersion")
	}
}

// SetOperatorExtraArgsInClusterConfiguration returns the kubeadm
// ClusterConfiguration with the operator's arguments replaced by args, in the
// document's kubeadm API shape. previous holds the arguments of every snapshot
// the cluster has had, so a flag dropped by any of them is removed even when
// several updates land before the rewrite runs. feature-gates is recomputed for
// kubernetesVersion. Only extraArgs change.
func SetOperatorExtraArgsInClusterConfiguration(
	clusterConfigYAML []byte,
	kubernetesVersion string,
	args ExtraArgs,
	previous []ExtraArgs,
) ([]byte, bool, error) {
	apiVersion, err := clusterConfigurationAPIVersion(clusterConfigYAML)
	if err != nil {
		return nil, false, err
	}

	switch apiVersion {
	case kubeadmv1beta3.APIVersion:
		var cc kubeadmv1beta3.ClusterConfiguration
		if err := yaml.Unmarshal(clusterConfigYAML, &cc); err != nil {
			return nil, false, fmt.Errorf("parsing v1beta3 ClusterConfiguration: %w", err)
		}
		rewritten, changed, err := rewriteOperatorArgs(kubernetesVersion, args, previous, ExtraArgs{
			APIServer:         cc.APIServer.ExtraArgs,
			ControllerManager: cc.ControllerManager.ExtraArgs,
			Scheduler:         cc.Scheduler.ExtraArgs,
		})
		if err != nil {
			return nil, false, err
		}
		cc.APIServer.ExtraArgs, cc.ControllerManager.ExtraArgs, cc.Scheduler.ExtraArgs =
			rewritten.APIServer, rewritten.ControllerManager, rewritten.Scheduler
		return marshalMerged(cc, changed)
	case kubeadmv1beta4.APIVersion:
		var cc kubeadmv1beta4.ClusterConfiguration
		if err := yaml.Unmarshal(clusterConfigYAML, &cc); err != nil {
			return nil, false, fmt.Errorf("parsing v1beta4 ClusterConfiguration: %w", err)
		}
		existing := ExtraArgs{
			APIServer:         argsMapV1beta4(cc.APIServer.ExtraArgs),
			ControllerManager: argsMapV1beta4(cc.ControllerManager.ExtraArgs),
			Scheduler:         argsMapV1beta4(cc.Scheduler.ExtraArgs),
		}
		rewritten, changed, err := rewriteOperatorArgs(kubernetesVersion, args, previous, existing)
		if err != nil {
			return nil, false, err
		}
		if changed {
			cc.APIServer.ExtraArgs = applyArgsV1beta4(cc.APIServer.ExtraArgs, existing.APIServer, rewritten.APIServer)
			cc.ControllerManager.ExtraArgs = applyArgsV1beta4(cc.ControllerManager.ExtraArgs, existing.ControllerManager, rewritten.ControllerManager)
			cc.Scheduler.ExtraArgs = applyArgsV1beta4(cc.Scheduler.ExtraArgs, existing.Scheduler, rewritten.Scheduler)
		}
		return marshalMerged(cc, changed)
	default:
		panic("clusterConfigurationAPIVersion returned an unsupported apiVersion")
	}
}

// argsMapV1beta4 converts a v1beta4 extraArgs list to a map. A name listed more
// than once keeps its last value.
func argsMapV1beta4(args []kubeadmv1beta4.Arg) map[string]string {
	out := make(map[string]string, len(args))
	for _, arg := range args {
		out[arg.Name] = arg.Value
	}
	return out
}

// applyArgsV1beta4 applies the change from before to after, both taken from
// argsMapV1beta4, to a v1beta4 extraArgs list. A name whose value is unchanged
// keeps its entries as they are, repeats included. A changed name keeps its first
// entry's place and drops its repeats, a removed name drops every entry, and a new
// name is appended.
func applyArgsV1beta4(args []kubeadmv1beta4.Arg, before, after map[string]string) []kubeadmv1beta4.Arg {
	out := make([]kubeadmv1beta4.Arg, 0, len(args)+len(after))
	replaced := make(map[string]bool)
	for _, arg := range args {
		value, kept := after[arg.Name]
		switch {
		case !kept:
		case value == before[arg.Name]:
			out = append(out, arg)
		case !replaced[arg.Name]:
			out = append(out, kubeadmv1beta4.Arg{Name: arg.Name, Value: value})
			replaced[arg.Name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(after)) {
		if _, ok := before[name]; !ok {
			out = append(out, kubeadmv1beta4.Arg{Name: name, Value: after[name]})
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// EtcdQuotaFromClusterConfiguration returns the local-etcd
// quota-backend-bytes value from a persisted kubeadm ClusterConfiguration.
func EtcdQuotaFromClusterConfiguration(clusterConfigYAML []byte) (string, error) {
	apiVersion, err := clusterConfigurationAPIVersion(clusterConfigYAML)
	if err != nil {
		return "", err
	}

	switch apiVersion {
	case kubeadmv1beta3.APIVersion:
		var cc kubeadmv1beta3.ClusterConfiguration
		if err := yaml.Unmarshal(clusterConfigYAML, &cc); err != nil {
			return "", fmt.Errorf("parsing v1beta3 ClusterConfiguration: %w", err)
		}
		if cc.Etcd.Local != nil {
			if quota := cc.Etcd.Local.ExtraArgs[etcdQuotaBackendBytesFlagName]; quota != "" {
				return quota, nil
			}
		}
	case kubeadmv1beta4.APIVersion:
		var cc kubeadmv1beta4.ClusterConfiguration
		if err := yaml.Unmarshal(clusterConfigYAML, &cc); err != nil {
			return "", fmt.Errorf("parsing v1beta4 ClusterConfiguration: %w", err)
		}
		if cc.Etcd.Local != nil {
			for _, arg := range cc.Etcd.Local.ExtraArgs {
				if arg.Name == etcdQuotaBackendBytesFlagName && arg.Value != "" {
					return arg.Value, nil
				}
			}
		}
	default:
		panic("clusterConfigurationAPIVersion returned an unsupported apiVersion")
	}

	return "", fmt.Errorf("%s not found in local etcd extraArgs", etcdQuotaBackendBytesFlagName)
}

// SetKubernetesVersionInClusterConfiguration sets kubernetesVersion to a
// normalized v-prefixed X.Y.Z value while preserving the document's kubeadm API
// shape. It rejects the same non-release formats as the replaced runbook.
func SetKubernetesVersionInClusterConfiguration(clusterConfigYAML []byte, version string) ([]byte, bool, error) {
	normalized, err := normalizeKubernetesVersion(version)
	if err != nil {
		return nil, false, err
	}
	apiVersion, err := clusterConfigurationAPIVersion(clusterConfigYAML)
	if err != nil {
		return nil, false, err
	}

	switch apiVersion {
	case kubeadmv1beta3.APIVersion:
		var cc kubeadmv1beta3.ClusterConfiguration
		if err := yaml.Unmarshal(clusterConfigYAML, &cc); err != nil {
			return nil, false, fmt.Errorf("parsing v1beta3 ClusterConfiguration: %w", err)
		}
		changed := cc.KubernetesVersion != normalized
		cc.KubernetesVersion = normalized
		return marshalMerged(cc, changed)
	case kubeadmv1beta4.APIVersion:
		var cc kubeadmv1beta4.ClusterConfiguration
		if err := yaml.Unmarshal(clusterConfigYAML, &cc); err != nil {
			return nil, false, fmt.Errorf("parsing v1beta4 ClusterConfiguration: %w", err)
		}
		changed := cc.KubernetesVersion != normalized
		cc.KubernetesVersion = normalized
		return marshalMerged(cc, changed)
	default:
		panic("clusterConfigurationAPIVersion returned an unsupported apiVersion")
	}
}

func normalizeKubernetesVersion(version string) (string, error) {
	version = strings.TrimPrefix(version, "v")
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return "", fmt.Errorf("invalid Kubernetes version %q: expected X.Y.Z or vX.Y.Z", version)
	}
	for _, part := range parts {
		if part == "" {
			return "", fmt.Errorf("invalid Kubernetes version %q: expected X.Y.Z or vX.Y.Z", version)
		}
		for _, char := range part {
			if char < '0' || char > '9' {
				return "", fmt.Errorf("invalid Kubernetes version %q: expected X.Y.Z or vX.Y.Z", version)
			}
		}
	}
	return "v" + version, nil
}

func marshalMerged(cc any, changed bool) ([]byte, bool, error) {
	out, err := yaml.Marshal(cc)
	if err != nil {
		return nil, false, fmt.Errorf("serializing merged ClusterConfiguration: %w", err)
	}
	return out, changed, nil
}

// setArgV1beta3 sets name=value in a v1beta3 extraArgs map (creating it if nil).
// Reports whether the map changed.
func setArgV1beta3(args map[string]string, name, value string) (map[string]string, bool) {
	if args[name] == value {
		return args, false
	}
	if args == nil {
		args = map[string]string{}
	}
	args[name] = value
	return args, true
}

// upsertNamed ensures desired appears once in items (at the first matching
// name, or appended if absent) and drops any trailing duplicates. Reports
// whether items changed.
func upsertNamed[T any](items []T, desired T, nameOf func(T) string, equal func(T, T) bool) ([]T, bool) {
	targetName := nameOf(desired)
	firstIdx := -1
	dupCount := 0
	for i, item := range items {
		if nameOf(item) == targetName {
			if firstIdx == -1 {
				firstIdx = i
			} else {
				dupCount++
			}
		}
	}
	if firstIdx == -1 {
		return append(items, desired), true
	}
	if dupCount == 0 {
		if equal(items[firstIdx], desired) {
			return items, false
		}
		items[firstIdx] = desired
		return items, true
	}
	out := make([]T, 0, len(items)-dupCount)
	for i, item := range items {
		if i == firstIdx {
			out = append(out, desired)
		} else if nameOf(item) != targetName {
			out = append(out, item)
		}
	}
	return out, true
}

// upsertArgV1beta4 sets name=value in a v1beta4 extraArgs list: it replaces the
// first matching entry in place, drops any trailing duplicates, or appends a
// new one. Reports whether the list changed.
func upsertArgV1beta4(args []kubeadmv1beta4.Arg, name, value string) ([]kubeadmv1beta4.Arg, bool) {
	return upsertNamed(
		args,
		kubeadmv1beta4.Arg{Name: name, Value: value},
		func(a kubeadmv1beta4.Arg) string { return a.Name },
		func(a, b kubeadmv1beta4.Arg) bool { return a == b },
	)
}

// upsertVolumeV1beta3 ensures desired is present once in a v1beta3 extraVolumes
// list, replacing the first matching entry and dropping trailing duplicates.
// Reports whether the list changed.
func upsertVolumeV1beta3(vols []kubeadmv1beta3.HostPathMount, desired kubeadmv1beta3.HostPathMount) ([]kubeadmv1beta3.HostPathMount, bool) {
	return upsertNamed(
		vols,
		desired,
		func(v kubeadmv1beta3.HostPathMount) string { return v.Name },
		func(a, b kubeadmv1beta3.HostPathMount) bool { return a == b },
	)
}

// upsertVolumeV1beta4 is upsertVolumeV1beta3 for the v1beta4 HostPathMount type.
func upsertVolumeV1beta4(vols []kubeadmv1beta4.HostPathMount, desired kubeadmv1beta4.HostPathMount) ([]kubeadmv1beta4.HostPathMount, bool) {
	return upsertNamed(
		vols,
		desired,
		func(v kubeadmv1beta4.HostPathMount) string { return v.Name },
		func(a, b kubeadmv1beta4.HostPathMount) bool { return a == b },
	)
}

// authenticationConfigVolumeV1beta4 mirrors authenticationConfigVolume() (the
// greenfield v1beta3 render) for the v1beta4 HostPathMount type, so both merge
// paths and the greenfield render converge on the same apiserver volume.
func authenticationConfigVolumeV1beta4() kubeadmv1beta4.HostPathMount {
	return kubeadmv1beta4.HostPathMount{
		Name:      AuthConfigVolumeName,
		HostPath:  defaultOIDCConfigDirectory,
		MountPath: defaultOIDCConfigDirectory,
		PathType:  corev1.HostPathDirectoryOrCreate,
		ReadOnly:  true,
	}
}

func encryptionVolumeV1beta4() kubeadmv1beta4.HostPathMount {
	return kubeadmv1beta4.HostPathMount{
		Name:      encryptionConfigVolumeName,
		HostPath:  defaultEncryptionConfigDirectory,
		MountPath: defaultEncryptionConfigDirectory,
		PathType:  corev1.HostPathDirectoryOrCreate,
		ReadOnly:  true,
	}
}
