// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestUnit_KubeletStopPodRunsOnAnyNode holds what lets the pod stop the
// kubelet of a control plane node: it names its node, so no scheduler places
// it, it tolerates each taint, and it reaches the systemd of the node.
func TestUnit_KubeletStopPodRunsOnAnyNode(t *testing.T) {
	pod := kubeletStopPod("cluster-cp-0001")

	require.Equal(t, "cluster-cp-0001", pod.Spec.NodeName)
	require.True(t, pod.Spec.HostPID)
	require.Equal(t, corev1.RestartPolicyNever, pod.Spec.RestartPolicy)
	require.Equal(t, []corev1.Toleration{{Operator: corev1.TolerationOpExists}}, pod.Spec.Tolerations)

	require.Len(t, pod.Spec.Containers, 1)
	container := pod.Spec.Containers[0]
	require.Equal(t, []string{"chroot", "/host", "/usr/bin/systemctl", "stop", "kubelet"}, container.Command)
	require.NotNil(t, container.SecurityContext)
	require.NotNil(t, container.SecurityContext.Privileged)
	require.True(t, *container.SecurityContext.Privileged)
	require.Equal(t, []corev1.VolumeMount{{Name: "host-root", MountPath: "/host"}}, container.VolumeMounts)

	require.Len(t, pod.Spec.Volumes, 1)
	require.NotNil(t, pod.Spec.Volumes[0].HostPath)
	require.Equal(t, "/", pod.Spec.Volumes[0].HostPath.Path)
}

func TestUnit_KubeletStopped(t *testing.T) {
	const nodeName = "cluster-cp-0001"
	podKey := client.ObjectKey{Namespace: corev1.NamespaceDefault, Name: "e2e-stop-kubelet-abcde"}

	node := func(status corev1.ConditionStatus) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName},
			Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{
				Type: corev1.NodeReady, Status: status, Reason: "KubeletReady",
			}}},
		}
	}
	pod := func(phase corev1.PodPhase, statuses ...corev1.ContainerStatus) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: podKey.Namespace, Name: podKey.Name},
			Status:     corev1.PodStatus{Phase: phase, ContainerStatuses: statuses},
		}
	}
	waiting := corev1.ContainerStatus{
		Name:  kubeletStopContainer,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
	}
	exited := corev1.ContainerStatus{
		Name:  kubeletStopContainer,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 127, Reason: "Error"}},
	}

	tests := []struct {
		name       string
		objects    []client.Object
		wantErr    string
		wantFailed bool
	}{
		{
			name:    "the node is not ready, so the kubelet stopped",
			objects: []client.Object{node(corev1.ConditionUnknown), pod(corev1.PodRunning)},
		},
		{
			name:    "the node is not ready and the pod is gone",
			objects: []client.Object{node(corev1.ConditionFalse)},
		},
		{
			name:    "the node is ready while the pod starts",
			objects: []client.Object{node(corev1.ConditionTrue), pod(corev1.PodPending, waiting)},
			wantErr: "tenant Node cluster-cp-0001 is still Ready; pod default/e2e-stop-kubelet-abcde is Pending: container stop-kubelet waiting ImagePullBackOff",
		},
		{
			name:    "the node is ready and the pod runs",
			objects: []client.Object{node(corev1.ConditionTrue), pod(corev1.PodRunning)},
			wantErr: "tenant Node cluster-cp-0001 is still Ready; pod default/e2e-stop-kubelet-abcde is Running",
		},
		{
			name:       "the node is ready and the pod failed",
			objects:    []client.Object{node(corev1.ConditionTrue), pod(corev1.PodFailed, exited)},
			wantErr:    "the pod that stops the kubelet failed: tenant Node cluster-cp-0001 is still Ready; pod default/e2e-stop-kubelet-abcde is Failed: container stop-kubelet exited 127 Error",
			wantFailed: true,
		},
		{
			name:    "the node is ready and the pod is gone",
			objects: []client.Object{node(corev1.ConditionTrue)},
			wantErr: `tenant Node cluster-cp-0001 is still Ready; getting pod default/e2e-stop-kubelet-abcde: pods "e2e-stop-kubelet-abcde" not found`,
		},
		{
			name:    "the node is gone",
			wantErr: `getting tenant Node cluster-cp-0001: nodes "cluster-cp-0001" not found`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, clientgoscheme.AddToScheme(scheme))
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(tt.objects...).Build()

			err := kubeletStopped(context.Background(), c, podKey, nodeName)

			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, tt.wantErr)
			if tt.wantFailed {
				require.ErrorIs(t, err, errKubeletStopPodFailed)
			} else {
				require.NotErrorIs(t, err, errKubeletStopPodFailed)
			}
		})
	}
}
