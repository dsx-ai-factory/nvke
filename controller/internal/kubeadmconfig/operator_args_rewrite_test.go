// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kubeadmconfig

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/yaml"

	kubeadmv1beta3 "github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig/thirdparty/kubeadmtypes/v1beta3"
	kubeadmv1beta4 "github.com/dsx-ai-factory/nvke/controller/internal/kubeadmconfig/thirdparty/kubeadmtypes/v1beta4"
)

// rewriteInput is a kubeadm-config ClusterConfiguration as NVKE leaves it on an
// encrypted 1.35 cluster whose snapshots A and B set operator arguments.
const rewriteInput = `apiVersion: kubeadm.k8s.io/v1beta3
kind: ClusterConfiguration
kubernetesVersion: v1.35.0
apiServer:
  extraArgs:
    audit-log-path: /var/log/kubernetes/audit.log
    encryption-provider-config: /etc/kubernetes/enc/encryption-config.yaml
    encryption-provider-config-automatic-reload: "true"
    feature-gates: ImageVolume=true,MaxUnavailableStatefulSet=true
    runtime-config: resource.k8s.io/v1beta2=true
  extraVolumes:
  - name: enc
    hostPath: /etc/kubernetes/enc
    mountPath: /etc/kubernetes/enc
    pathType: DirectoryOrCreate
    readOnly: true
controllerManager:
  extraArgs:
    bind-address: 127.0.0.1
    terminated-pod-gc-threshold: "100"
scheduler:
  extraArgs:
    bind-address: 127.0.0.1
    v: "4"
`

func TestSetOperatorExtraArgsInClusterConfiguration(t *testing.T) {
	// Snapshot A set runtime-config and a terminated-pod-gc-threshold, before
	// NVKE reserved that flag. Snapshot B replaced runtime-config with a gate on
	// kube-apiserver and set the scheduler's verbosity.
	previous := []ExtraArgs{
		{
			APIServer:         map[string]string{"runtime-config": "resource.k8s.io/v1beta2=true"},
			ControllerManager: map[string]string{"terminated-pod-gc-threshold": "100"},
		},
		{
			APIServer: map[string]string{featureGatesFlag: "MaxUnavailableStatefulSet=true"},
			Scheduler: map[string]string{"v": "4"},
		},
	}
	nvkeAPIServerArgs := map[string]string{
		"audit-log-path":                       "/var/log/kubernetes/audit.log",
		encryptionProviderConfigFlagName:       "/etc/kubernetes/enc/encryption-config.yaml",
		encryptionProviderConfigReloadFlagName: "true",
	}
	withNVKE := func(extra map[string]string) map[string]string {
		out := maps.Clone(nvkeAPIServerArgs)
		maps.Copy(out, extra)
		return out
	}

	tests := []struct {
		name    string
		version string
		args    ExtraArgs
		want    map[component]map[string]string
		wantErr string
	}{
		{
			name:    "sets the new arguments and removes what earlier snapshots set",
			version: imageVolumeVersion,
			args: ExtraArgs{
				APIServer: map[string]string{"max-requests-inflight": "800"},
				Scheduler: map[string]string{featureGatesFlag: "SchedulerAsyncAPICalls=true"},
			},
			want: map[component]map[string]string{
				componentAPIServer: withNVKE(map[string]string{"max-requests-inflight": "800", featureGatesFlag: "ImageVolume=true"}),
				// terminated-pod-gc-threshold is NVKE's now, so the rewrite leaves it.
				componentControllerManager: {"bind-address": "127.0.0.1", "terminated-pod-gc-threshold": "100"},
				componentScheduler:         {"bind-address": "127.0.0.1", featureGatesFlag: "SchedulerAsyncAPICalls=true"},
			},
		},
		{
			name:    "an upgrade to 1.36 drops NVKE's ImageVolume gate and keeps the operator's",
			version: noImageVolumeVersion,
			args:    ExtraArgs{APIServer: map[string]string{featureGatesFlag: "MaxUnavailableStatefulSet=true"}, Scheduler: map[string]string{"v": "4"}},
			want: map[component]map[string]string{
				componentAPIServer:         withNVKE(map[string]string{featureGatesFlag: "MaxUnavailableStatefulSet=true"}),
				componentControllerManager: {"bind-address": "127.0.0.1", "terminated-pod-gc-threshold": "100"},
				componentScheduler:         {"bind-address": "127.0.0.1", "v": "4"},
			},
		},
		{
			name:    "no gates at all removes feature-gates",
			version: noImageVolumeVersion,
			want: map[component]map[string]string{
				componentAPIServer:         nvkeAPIServerArgs,
				componentControllerManager: {"bind-address": "127.0.0.1", "terminated-pod-gc-threshold": "100"},
				componentScheduler:         {"bind-address": "127.0.0.1"},
			},
		},
		{
			name:    "a flag NVKE sets",
			version: noImageVolumeVersion,
			args:    ExtraArgs{ControllerManager: map[string]string{"terminated-pod-gc-threshold": "200"}},
			wantErr: `controllerManager.extraArgs: flag "terminated-pod-gc-threshold" is set by NVKE`,
		},
	}

	for _, shape := range []string{kubeadmv1beta3.APIVersion, kubeadmv1beta4.APIVersion} {
		input := rewriteInputIn(t, shape)
		for _, tt := range tests {
			t.Run(shape+"/"+tt.name, func(t *testing.T) {
				got, changed, err := SetOperatorExtraArgsInClusterConfiguration(input, tt.version, tt.args, previous)
				if tt.wantErr != "" {
					require.ErrorContains(t, err, tt.wantErr)
					return
				}
				require.NoError(t, err)
				assert.True(t, changed)
				assert.Equal(t, tt.want, componentArgs(t, got))

				apiVersion, err := clusterConfigurationAPIVersion(got)
				require.NoError(t, err)
				assert.Equal(t, shape, apiVersion)
				_, ok := findVolume(t, got, encryptionConfigVolumeName)
				assert.True(t, ok, "the enc volume is kept")

				again, changed, err := SetOperatorExtraArgsInClusterConfiguration(got, tt.version, tt.args, previous)
				require.NoError(t, err)
				assert.False(t, changed)
				assert.Equal(t, string(got), string(again))
			})
		}
	}
}

func TestSetOperatorExtraArgsKeepsRepeatedV1beta4Args(t *testing.T) {
	arg := func(name, value string) kubeadmv1beta4.Arg { return kubeadmv1beta4.Arg{Name: name, Value: value} }
	apiServer := []kubeadmv1beta4.Arg{
		arg("tls-sni-cert-key", "/etc/a.crt,/etc/a.key"),
		arg("audit-log-path", "/var/log/kubernetes/audit.log"),
		arg("tls-sni-cert-key", "/etc/b.crt,/etc/b.key"),
	}
	previous := []ExtraArgs{{Scheduler: map[string]string{"v": "4"}}}

	tests := []struct {
		name          string
		scheduler     []kubeadmv1beta4.Arg
		args          ExtraArgs
		wantScheduler []kubeadmv1beta4.Arg
	}{
		{
			name:          "a scheduler-only change leaves the API server's repeated arguments alone",
			scheduler:     []kubeadmv1beta4.Arg{arg("bind-address", "127.0.0.1"), arg("v", "4")},
			args:          ExtraArgs{Scheduler: map[string]string{"v": "2", "kube-api-qps": "100"}},
			wantScheduler: []kubeadmv1beta4.Arg{arg("bind-address", "127.0.0.1"), arg("v", "2"), arg("kube-api-qps", "100")},
		},
		{
			name:          "a changed name that was repeated keeps one entry in the first place",
			scheduler:     []kubeadmv1beta4.Arg{arg("v", "4"), arg("bind-address", "127.0.0.1"), arg("v", "4")},
			args:          ExtraArgs{Scheduler: map[string]string{"v": "2"}},
			wantScheduler: []kubeadmv1beta4.Arg{arg("v", "2"), arg("bind-address", "127.0.0.1")},
		},
		{
			name:          "a removed name loses every entry",
			scheduler:     []kubeadmv1beta4.Arg{arg("v", "4"), arg("bind-address", "127.0.0.1"), arg("v", "4")},
			wantScheduler: []kubeadmv1beta4.Arg{arg("bind-address", "127.0.0.1")},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := kubeadmv1beta4.ClusterConfiguration{
				TypeMeta:          metav1.TypeMeta{APIVersion: kubeadmv1beta4.APIVersion, Kind: "ClusterConfiguration"},
				KubernetesVersion: noImageVolumeVersion,
			}
			cc.APIServer.ExtraArgs = slices.Clone(apiServer)
			cc.Scheduler.ExtraArgs = tt.scheduler
			input, err := yaml.Marshal(cc)
			require.NoError(t, err)

			got, changed, err := SetOperatorExtraArgsInClusterConfiguration(input, noImageVolumeVersion, tt.args, previous)
			require.NoError(t, err)
			assert.True(t, changed)

			var out kubeadmv1beta4.ClusterConfiguration
			require.NoError(t, yaml.Unmarshal(got, &out))
			assert.Equal(t, apiServer, out.APIServer.ExtraArgs)
			assert.Equal(t, tt.wantScheduler, out.Scheduler.ExtraArgs)
		})
	}
}

// rewriteInputIn returns rewriteInput in the kubeadm API shape apiVersion.
func rewriteInputIn(t *testing.T, apiVersion string) []byte {
	t.Helper()
	if apiVersion == kubeadmv1beta3.APIVersion {
		return []byte(rewriteInput)
	}
	var cc kubeadmv1beta3.ClusterConfiguration
	require.NoError(t, yaml.Unmarshal([]byte(rewriteInput), &cc))
	out, err := yaml.Marshal(clusterConfigurationV1beta4(cc))
	require.NoError(t, err)
	return out
}

// componentArgs returns each component's extraArgs from a ClusterConfiguration
// in either shape.
func componentArgs(t *testing.T, clusterConfigYAML []byte) map[component]map[string]string {
	t.Helper()
	apiVersion, err := clusterConfigurationAPIVersion(clusterConfigYAML)
	require.NoError(t, err)
	if apiVersion == kubeadmv1beta3.APIVersion {
		var cc kubeadmv1beta3.ClusterConfiguration
		require.NoError(t, yaml.Unmarshal(clusterConfigYAML, &cc))
		return map[component]map[string]string{
			componentAPIServer:         cc.APIServer.ExtraArgs,
			componentControllerManager: cc.ControllerManager.ExtraArgs,
			componentScheduler:         cc.Scheduler.ExtraArgs,
		}
	}
	var cc kubeadmv1beta4.ClusterConfiguration
	require.NoError(t, yaml.Unmarshal(clusterConfigYAML, &cc))
	return map[component]map[string]string{
		componentAPIServer:         argsMapV1beta4(cc.APIServer.ExtraArgs),
		componentControllerManager: argsMapV1beta4(cc.ControllerManager.ExtraArgs),
		componentScheduler:         argsMapV1beta4(cc.Scheduler.ExtraArgs),
	}
}
