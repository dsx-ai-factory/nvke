// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	kubeadmv1beta3 "github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig/thirdparty/kubeadmtypes/v1beta3"
)

// ExtraArgs holds the operator's flags for each control-plane component, as a
// map from flag name without the leading "--" to its value.
type ExtraArgs struct {
	APIServer         map[string]string
	ControllerManager map[string]string
	Scheduler         map[string]string
	// LoadBalancedEndpoint selects NVKE's defaults for an API endpoint behind a
	// load balancer that NVKE does not manage.
	LoadBalancedEndpoint bool
}

// component names a control-plane component as kubeadm's ClusterConfiguration
// and the NVKE controller API do.
type component string

const (
	componentAPIServer         component = "apiServer"
	componentControllerManager component = "controllerManager"
	componentScheduler         component = "scheduler"
)

// nvkeSetFlags lists every flag the renderer can set on a component, whether or
// not it sets it for a given cluster: in clusterConfiguration and in the
// kubeadm-config rewrites in configmap.go. An operator argument for one of them
// is rejected, because NVKE's security settings and its own rollouts depend on
// them. feature-gates is not listed: operator gates are merged with NVKE's.
// Neither are the defaults in nvkeDefaultFlags, which an operator replaces.
// TestNVKESetFlagsMatchRenderer fails when the renderer and these lists disagree.
//
// A change that adds a flag here must also write NVKE's value into existing
// clusters' kubeadm-config, as MergeOIDCIntoClusterConfiguration does:
// rewriteOperatorArgs never removes a listed flag, so an operator's earlier
// value would otherwise stay there.
func nvkeSetFlags(c component) []string {
	switch c {
	case componentAPIServer:
		return []string{
			"enable-admission-plugins",
			"audit-policy-file",
			"audit-log-path",
			"audit-log-maxage",
			"audit-log-maxbackup",
			"audit-log-maxsize",
			"kubelet-certificate-authority",
			etcdCompactionIntervalFlagName,
			profilingFlag,
			bindAddressFlag,
			"service-account-extend-token-expiration",
			"tls-cipher-suites",
			"shutdown-send-retry-after",
			"shutdown-watch-termination-grace-period",
			encryptionProviderConfigFlagName,
			encryptionProviderConfigReloadFlagName,
			AuthConfigFlagName,
		}
	case componentControllerManager:
		return []string{profilingFlag, bindAddressFlag, "secondary-node-eviction-rate", "large-cluster-size-threshold", "terminated-pod-gc-threshold"}
	case componentScheduler:
		return []string{profilingFlag, bindAddressFlag}
	default:
		return nil
	}
}

// nvkeDefaultFlags lists the flags NVKE sets that an operator argument replaces.
func nvkeDefaultFlags(c component) []string {
	if c == componentAPIServer {
		return []string{shutdownDelayFlag}
	}
	return nil
}

// nvkeDefaultValue returns NVKE's value for a flag in nvkeDefaultFlags.
func nvkeDefaultValue(c component, name string, loadBalancedEndpoint bool) (string, bool) {
	if c == componentAPIServer && name == shutdownDelayFlag {
		return nvkeAPIServerShutdownDelay(loadBalancedEndpoint), true
	}
	return "", false
}

// validateDefaultFlag checks an operator value for a flag in nvkeDefaultFlags.
func validateDefaultFlag(name, value string) error {
	if name == shutdownDelayFlag {
		_, err := parseShutdownDelay(value)
		return err
	}
	return nil
}

// parseShutdownDelay parses a shutdown-delay-duration value.
func parseShutdownDelay(value string) (time.Duration, error) {
	delay, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("flag %q must be a duration such as 45s: %w", shutdownDelayFlag, err)
	}
	if delay < 0 {
		return 0, fmt.Errorf("flag %q must not be negative, got %q", shutdownDelayFlag, value)
	}
	return delay, nil
}

// APIServerShutdownDelay returns the operator's shutdown-delay-duration, or "".
func (a ExtraArgs) APIServerShutdownDelay() string {
	return a.APIServer[shutdownDelayFlag]
}

// LongestAPIServerShutdownDelay returns the longest operator
// shutdown-delay-duration in args, or "" when none of them sets one.
func LongestAPIServerShutdownDelay(args ...ExtraArgs) (string, error) {
	longest, longestDelay := "", time.Duration(-1)
	for _, a := range args {
		value := a.APIServerShutdownDelay()
		if value == "" {
			continue
		}
		delay, err := parseShutdownDelay(value)
		if err != nil {
			return "", err
		}
		if delay > longestDelay {
			longest, longestDelay = value, delay
		}
	}
	return longest, nil
}

var (
	// flagNameRE accepts only lowercase words joined by single hyphens.
	// Components parse flags with pflag's WordSepNormalizeFunc, which turns "_"
	// into "-", so "enable_admission_plugins" would otherwise pass the
	// nvkeSetFlags check and still override enable-admission-plugins. It also
	// rejects a leading "--", which would render as "----name".
	flagNameRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

	featureGateNameRE = regexp.MustCompile(`^[A-Za-z0-9]+$`)
)

// ValidateExtraArgs reports the first operator argument that would not render
// for kubernetesVersion: a malformed flag name, a flag NVKE sets, a
// feature-gates value that doesn't parse, or a gate that contradicts NVKE's.
func ValidateExtraArgs(kubernetesVersion string, args ExtraArgs) error {
	var cc kubeadmv1beta3.ClusterConfiguration
	return applyExtraArgs(&cc, kubernetesVersion, args)
}

// applyExtraArgs merges the operator's arguments into each component's
// extraArgs in cc, after the flags NVKE set there.
func applyExtraArgs(cc *kubeadmv1beta3.ClusterConfiguration, kubernetesVersion string, args ExtraArgs) error {
	targets := []struct {
		component component
		extraArgs *map[string]string
		operator  map[string]string
	}{
		{componentAPIServer, &cc.APIServer.ExtraArgs, args.APIServer},
		{componentControllerManager, &cc.ControllerManager.ExtraArgs, args.ControllerManager},
		{componentScheduler, &cc.Scheduler.ExtraArgs, args.Scheduler},
	}
	for _, t := range targets {
		merged, err := mergeComponentArgs(t.component, kubernetesVersion, *t.extraArgs, t.operator)
		if err != nil {
			return fmt.Errorf("%s.extraArgs: %w", t.component, err)
		}
		*t.extraArgs = merged
	}
	return nil
}

// rewriteOperatorArgs applies SetOperatorExtraArgsInClusterConfiguration's
// rules to current, each component's extraArgs, and reports whether any changed.
func rewriteOperatorArgs(kubernetesVersion string, args ExtraArgs, previous []ExtraArgs, current ExtraArgs) (ExtraArgs, bool, error) {
	components := []component{componentAPIServer, componentControllerManager, componentScheduler}
	rewritten := make([]map[string]string, len(components))
	changed := false
	for i, c := range components {
		operator := args.of(c)
		base := maps.Clone(current.of(c))
		if base == nil {
			base = map[string]string{}
		}
		for _, p := range previous {
			for name := range p.of(c) {
				if _, kept := operator[name]; kept || slices.Contains(nvkeSetFlags(c), name) {
					continue
				}
				if value, ok := nvkeDefaultValue(c, name, args.LoadBalancedEndpoint); ok {
					base[name] = value
					continue
				}
				delete(base, name)
			}
		}
		delete(base, featureGatesFlag)
		if gates := nvkeFeatureGates(c, kubernetesVersion); len(gates) > 0 {
			base[featureGatesFlag] = formatFeatureGates(gates)
		}
		merged, err := mergeComponentArgs(c, kubernetesVersion, base, operator)
		if err != nil {
			return ExtraArgs{}, false, fmt.Errorf("%s.extraArgs: %w", c, err)
		}
		rewritten[i] = current.of(c)
		if !maps.Equal(current.of(c), merged) {
			rewritten[i], changed = merged, true
		}
	}
	return ExtraArgs{APIServer: rewritten[0], ControllerManager: rewritten[1], Scheduler: rewritten[2]}, changed, nil
}

// of returns component c's arguments.
func (a ExtraArgs) of(c component) map[string]string {
	switch c {
	case componentAPIServer:
		return a.APIServer
	case componentControllerManager:
		return a.ControllerManager
	case componentScheduler:
		return a.Scheduler
	default:
		return nil
	}
}

// mergeComponentArgs returns base with the operator's flags added. base is
// returned unchanged when there are none, so a cluster without arguments
// renders exactly as before.
func mergeComponentArgs(c component, kubernetesVersion string, base, operator map[string]string) (map[string]string, error) {
	if len(operator) == 0 {
		return base, nil
	}
	merged := maps.Clone(base)
	if merged == nil {
		merged = make(map[string]string, len(operator))
	}
	// Sorted, so a request with several bad flags always reports the same one.
	for _, name := range slices.Sorted(maps.Keys(operator)) {
		value := operator[name]
		if !flagNameRE.MatchString(name) {
			return nil, fmt.Errorf("flag name %q must be lowercase words joined by hyphens, without the leading --", name)
		}
		if name == featureGatesFlag {
			gates, err := mergeFeatureGates(c, kubernetesVersion, value)
			if err != nil {
				return nil, err
			}
			merged[name] = gates
			continue
		}
		if slices.Contains(nvkeDefaultFlags(c), name) {
			if err := validateDefaultFlag(name, value); err != nil {
				return nil, err
			}
			merged[name] = value
			continue
		}
		if slices.Contains(nvkeSetFlags(c), name) {
			return nil, fmt.Errorf("flag %q is set by NVKE and can't be overridden", name)
		}
		merged[name] = value
	}
	return merged, nil
}

// mergeFeatureGates parses the operator's feature-gates value, merges it with
// the gates NVKE sets on the component and renders the result sorted by name.
func mergeFeatureGates(c component, kubernetesVersion, value string) (string, error) {
	gates, err := parseFeatureGates(value)
	if err != nil {
		return "", err
	}
	for name, enabled := range nvkeFeatureGates(c, kubernetesVersion) {
		if operatorEnabled, ok := gates[name]; ok && operatorEnabled != enabled {
			return "", fmt.Errorf("feature gate %q contradicts NVKE, which sets it to %t on Kubernetes %s", name, enabled, kubernetesVersion)
		}
		gates[name] = enabled
	}
	return formatFeatureGates(gates), nil
}

// parseFeatureGates parses a comma-separated list of Name=true or Name=false.
func parseFeatureGates(value string) (map[string]bool, error) {
	if strings.TrimSpace(value) == "" {
		return nil, errors.New("feature-gates is empty")
	}
	gates := map[string]bool{}
	for entry := range strings.SplitSeq(value, ",") {
		name, setting, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if !ok || !featureGateNameRE.MatchString(name) || (setting != "true" && setting != "false") {
			return nil, fmt.Errorf("feature-gates entry %q is not Name=true or Name=false", strings.TrimSpace(entry))
		}
		// AllAlpha and AllBeta set every gate of a stage, including gates a
		// later Kubernetes version adds, so an upgrade would turn on features
		// nobody chose. Gates have to be named one by one.
		if name == "AllAlpha" || name == "AllBeta" {
			return nil, fmt.Errorf("feature gate %q sets every gate of a stage and isn't accepted; name the gates you need", name)
		}
		if _, seen := gates[name]; seen {
			return nil, fmt.Errorf("feature gate %q is set more than once", name)
		}
		gates[name] = setting == "true"
	}
	return gates, nil
}

func formatFeatureGates(gates map[string]bool) string {
	entries := make([]string, 0, len(gates))
	for _, name := range slices.Sorted(maps.Keys(gates)) {
		entries = append(entries, name+"="+strconv.FormatBool(gates[name]))
	}
	return strings.Join(entries, ",")
}

// nvkeFeatureGates returns the gates NVKE sets on a component for
// kubernetesVersion: today only ImageVolume, on kube-apiserver, below its GA.
func nvkeFeatureGates(c component, kubernetesVersion string) map[string]bool {
	if c != componentAPIServer || !needsImageVolumeFeatureGate(kubernetesVersion) {
		return nil
	}
	return map[string]bool{imageVolumeFeatureGate: true}
}
