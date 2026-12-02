// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/kube"
)

const (
	kubeletStopContainer = "stop-kubelet"
	// kubeletStopTimeout is the time the tenant cluster gets to see that a
	// kubelet stopped. The pod must start first, and then the cluster waits
	// for its node monitor grace period, which is under a minute, before it
	// takes Ready from the Node.
	kubeletStopTimeout = 5 * time.Minute
)

// errKubeletStopPodFailed reports that the pod of kubeletStopPod ended with an
// error, so the kubelet of its node goes on.
var errKubeletStopPodFailed = errors.New("the pod that stops the kubelet failed")

// kubeletStopPod returns a pod that stops the kubelet of the node it runs on.
// It is the pod of triggerKubeletServingCertificateRotation with another
// command: bound to the node by name, with the process IDs and the root of the
// node, and with a toleration for each taint, so it also runs on a control
// plane node.
func kubeletStopPod(nodeName string) *corev1.Pod {
	privileged := true
	hostPathType := corev1.HostPathDirectory
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "e2e-stop-kubelet-",
			Namespace:    corev1.NamespaceDefault,
		},
		Spec: corev1.PodSpec{
			NodeName:      nodeName,
			HostPID:       true,
			RestartPolicy: corev1.RestartPolicyNever,
			Tolerations: []corev1.Toleration{{
				Operator: corev1.TolerationOpExists,
			}},
			Containers: []corev1.Container{{
				Name:    kubeletStopContainer,
				Image:   kube.KubectlImage,
				Command: []string{"chroot", "/host", "/usr/bin/systemctl", "stop", "kubelet"},
				SecurityContext: &corev1.SecurityContext{
					Privileged: &privileged,
				},
				VolumeMounts: []corev1.VolumeMount{{
					Name:      "host-root",
					MountPath: "/host",
				}},
			}},
			Volumes: []corev1.Volume{{
				Name: "host-root",
				VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
					Path: "/",
					Type: &hostPathType,
				}},
			}},
		},
	}
}

// stopKubeletThroughPod stops the kubelet of a node with a pod on that node,
// and returns when the tenant cluster no longer has the Node as Ready. It is
// for a node that the test cannot reach with Docker.
//
// The kubelet that would report the end of the pod is the one that the pod
// stops. So the pod never reaches a final phase, and kube.RunPod would wait
// for one until its limit. The Node is what shows that the command ran.
func stopKubeletThroughPod(ctx context.Context, adminClient client.Client, nodeName string) {
	GinkgoHelper()

	pod := kubeletStopPod(nodeName)
	Expect(adminClient.Create(ctx, pod)).To(Succeed(), "should create the pod that stops the kubelet of %s", nodeName)

	Eventually(func(ctx context.Context) error {
		err := kubeletStopped(ctx, adminClient, client.ObjectKeyFromObject(pod), nodeName)
		if errors.Is(err, errKubeletStopPodFailed) {
			return StopTrying(err.Error())
		}
		return err
	}).WithContext(ctx).WithTimeout(kubeletStopTimeout).WithPolling(5*time.Second).
		Should(Succeed(), "the tenant cluster should see that the kubelet of %s stopped", nodeName)

	// No kubelet ends this pod, so without a grace period. A delete of the
	// node then drains the pods that it drains on a node of another backend.
	Expect(client.IgnoreNotFound(adminClient.Delete(ctx, pod, client.GracePeriodSeconds(0)))).To(Succeed(),
		"should remove the pod that stopped the kubelet of %s", nodeName)
}

// kubeletStopped returns nil when the tenant cluster no longer has the Node as
// Ready. While the Node is Ready it returns an error that says what the pod of
// kubeletStopPod does, and that error wraps errKubeletStopPodFailed when the
// pod ended with an error.
func kubeletStopped(ctx context.Context, c client.Client, podKey client.ObjectKey, nodeName string) error {
	var node corev1.Node
	if err := c.Get(ctx, client.ObjectKey{Name: nodeName}, &node); err != nil {
		return fmt.Errorf("getting tenant Node %s: %w", nodeName, err)
	}
	if ready, _ := kubernetesNodeReady(&node); !ready {
		return nil
	}

	var pod corev1.Pod
	if err := c.Get(ctx, podKey, &pod); err != nil {
		return fmt.Errorf("tenant Node %s is still Ready; getting pod %s: %w", nodeName, podKey, err)
	}
	state := fmt.Sprintf("tenant Node %s is still Ready; pod %s is %s", nodeName, podKey, pod.Status.Phase)
	if details := kube.PodStatusDetails(&pod); len(details) > 0 {
		state += ": " + strings.Join(details, "; ")
	}
	if pod.Status.Phase == corev1.PodFailed {
		return fmt.Errorf("%w: %s", errKubeletStopPodFailed, state)
	}
	return errors.New(state)
}
