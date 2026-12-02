// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/test/e2e/internal/kube"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/kubebench"
)

const (
	// cisDriftFile is the file the CIS demo changes, to show that a scan finds
	// a setting changed after the cluster was configured. Check cisDriftCheck
	// requires mode 600 or stricter on it, and the register has no entry for
	// that check, so a looser mode is a violation.
	cisDriftFile  = "/etc/kubernetes/manifests/kube-apiserver.yaml"
	cisDriftCheck = "1.1.1"
	// cisDriftMode is the mode the demo sets. Any user on the node can read a
	// file with this mode.
	cisDriftMode      = "644"
	cisDriftContainer = "chmod"
)

// validateCISBenchmarkCatchesDrift is the third scenario of the CIS demo. It
// sets cisDriftFile to cisDriftMode on one control-plane node and asserts that
// a scan reports cisDriftCheck on that node as its only violation. It then
// restores the original mode and asserts that the scan passes. The entry must
// run with ContinueOnFailure, so that the mode is restored even when the scan
// does not report the change.
func validateCISBenchmarkCatchesDrift(test *tenantTest) {
	var node, mode string
	It("loosens the API server manifest's file mode on a control-plane node", func(ctx context.Context) {
		node = expectSucceed(firstControlPlaneNode(ctx, test))
		mode = expectSucceed(chmodOnNode(ctx, test, node, cisDriftMode))
		GinkgoWriter.Printf("%s on %s: mode %s, was %s\n", cisDriftFile, node, cisDriftMode, mode)
	}, Label("cis-benchmark"), NodeTimeout(5*time.Minute))

	It("reports the loosened file mode in a CIS benchmark scan", func(ctx context.Context) {
		Expect(node).NotTo(BeEmpty(), "no node's file mode was changed")
		scanner, outDir, err := tenantScanner(ctx, test, "with a loosened file mode")
		Expect(err).NotTo(HaveOccurred())
		out, err := kubebench.Check(ctx, scanner, kubebench.ClusterTenant, outDir)
		Expect(err).NotTo(HaveOccurred(), "scanning the tenant cluster with kube-bench")
		GinkgoWriter.Println(out.Summary())
		Expect(out.Violations).To(ConsistOf(SatisfyAll(
			HaveField("Node", node),
			HaveField("Result.TestNumber", cisDriftCheck),
		)), out.Summary())
	}, Label("cis-benchmark"), NodeTimeout(cisBenchmarkTimeout))

	It("restores the file mode and passes the CIS benchmark scan again", func(ctx context.Context) {
		Expect(mode).NotTo(BeEmpty(), "no node's file mode was changed")
		expectSucceed(chmodOnNode(ctx, test, node, mode))
		scanner, outDir, err := tenantScanner(ctx, test, "after the file mode is restored")
		Expect(err).NotTo(HaveOccurred())
		expectCISBenchmarkPasses(ctx, scanner, kubebench.ClusterTenant, outDir)
	}, Label("cis-benchmark"), NodeTimeout(cisBenchmarkTimeout))
}

// firstControlPlaneNode returns the name of the tenant's control-plane node that sorts first.
func firstControlPlaneNode(ctx context.Context, test *tenantTest) (string, error) {
	tenantClient, err := test.tenantClients.GetClient(ctx, test.cluster.Name)
	if err != nil {
		return "", fmt.Errorf("getting the tenant client: %w", err)
	}
	var nodes corev1.NodeList
	if err := tenantClient.List(ctx, &nodes, client.MatchingLabels{"node-role.kubernetes.io/control-plane": ""}); err != nil {
		return "", fmt.Errorf("listing control-plane nodes: %w", err)
	}
	if len(nodes.Items) == 0 {
		return "", errors.New("the tenant has no control-plane node")
	}
	names := make([]string, 0, len(nodes.Items))
	for i := range nodes.Items {
		names = append(names, nodes.Items[i].Name)
	}
	slices.Sort(names)
	return names[0], nil
}

// chmodOnNode sets the mode of cisDriftFile on node to mode, an octal mode such
// as "600". It runs a privileged pod to do it, and returns the file's previous
// mode.
func chmodOnNode(ctx context.Context, test *tenantTest, node, mode string) (string, error) {
	adminClient, err := test.tenantClients.GetAdminClient(ctx, test.cluster.Name)
	if err != nil {
		return "", fmt.Errorf("getting the tenant admin client: %w", err)
	}
	privileged := true
	hostPathType := corev1.HostPathDirectory
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "e2e-cis-drift-", Namespace: corev1.NamespaceDefault},
		Spec: corev1.PodSpec{
			NodeName:      node,
			RestartPolicy: corev1.RestartPolicyNever,
			Tolerations:   []corev1.Toleration{{Operator: corev1.TolerationOpExists}},
			Containers: []corev1.Container{{
				Name:    cisDriftContainer,
				Image:   kube.KubectlImage,
				Command: []string{"/bin/sh", "-ec"},
				Args: []string{fmt.Sprintf(`
old="$(chroot /host stat -c %%a %[1]s)"
chroot /host chmod %[2]s %[1]s
printf '%%s' "$old" > /dev/termination-log
`, cisDriftFile, mode)},
				SecurityContext: &corev1.SecurityContext{Privileged: &privileged},
				VolumeMounts:    []corev1.VolumeMount{{Name: "host-root", MountPath: "/host"}},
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
	_, previous, err := kube.RunPod(ctx, adminClient, pod, cisDriftContainer, 2*time.Minute)
	if err != nil {
		return "", fmt.Errorf("setting %s to mode %s on %s: %w", cisDriftFile, mode, node, err)
	}
	previous = strings.TrimSpace(previous)
	if previous == "" {
		return "", fmt.Errorf("setting %s to mode %s on %s: the pod did not report the previous mode", cisDriftFile, mode, node)
	}
	return previous, nil
}
