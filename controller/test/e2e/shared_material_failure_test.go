// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// exportSharedMaterialMethod is the node agent RPC a relay source serves, as
// the agent's audit log names it.
const exportSharedMaterialMethod = "/proto.NodeAgent/ExportSharedMaterial"

// validateSharedMaterialSourceDown pauses the oldest control-plane node's
// container, then adds a control-plane node. The relay has to export the shared
// material from another node, so the join finishes inside the provision
// timeout while the paused node stays down. The spec then unpauses the node
// and returns the control plane to its desired count.
func validateSharedMaterialSourceDown(test *tenantTest) {
	It("joins a control-plane node from another source while the oldest is paused", func(ctx context.Context) {
		requireNodeContainers(test.spec)
		Expect(test.spec.ControlPlane.Config).NotTo(BeNil(), "this check scales the cluster-level control plane")
		desired := test.spec.ControlPlane.Config.DesiredCount
		Expect(desired).To(BeNumerically(">=", 2), "the relay needs a second source")
		Expect(test.nvke.WaitForJoinedControlPlaneNodes(ctx, test.cluster.ID, desired)).To(Succeed())

		before := expectSucceed(test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true))
		containers := make([]string, 0, len(before))
		for _, node := range before {
			containers = append(containers, expectSucceed(nodeContainerName(ctx, node.Name)))
		}
		paused := expectSucceed(oldestContainer(ctx, containers))
		var others []string
		for _, container := range containers {
			if container != paused {
				others = append(others, container)
			}
		}
		// The audit log records the node's own clock.
		since := expectSucceed(nodeClock(ctx, others[0]))

		// Cleanups run last first: unpause, then restore the count.
		DeferCleanup(func(ctx context.Context) {
			_, _ = test.nvke.UpdateControlPlaneDesiredCount(ctx, test.cluster.ID, desired)
		}, NodeTimeout(time.Minute))
		By("Pausing " + paused + ", the oldest control-plane node")
		Expect(runDockerCommand(ctx, "pause", paused)).To(Succeed())
		DeferCleanup(func(ctx context.Context) {
			_ = runDockerCommand(ctx, "unpause", paused)
		}, NodeTimeout(time.Minute))

		By(fmt.Sprintf("Scaling the control plane to %d while %s is paused", desired+1, paused))
		start := time.Now()
		expectSucceed(test.nvke.UpdateControlPlaneDesiredCount(ctx, test.cluster.ID, desired+1))
		Expect(test.nvke.WaitForJoinedControlPlaneNodes(ctx, test.cluster.ID, desired+1)).To(Succeed(),
			"a control-plane node should join from another source while %s is paused", paused)
		AddReportEntry("control-plane join with the oldest source paused", time.Since(start).Round(time.Second).String())

		By("Unpausing " + paused)
		Expect(runDockerCommand(ctx, "unpause", paused)).To(Succeed())

		By("Finding a successful ExportSharedMaterial in the audit log of a node other than " + paused)
		var sources []string
		for _, container := range others {
			audit := expectSucceed(nodeOutput(ctx, container, "cat", agentAuditLogPath))
			if exportedSharedMaterialSince(audit, since) {
				sources = append(sources, container)
			}
		}
		Expect(sources).NotTo(BeEmpty(),
			"no control-plane node other than %s records a successful %s since %s", paused, exportSharedMaterialMethod, since)

		By("Waiting for every control-plane node, the unpaused one included, to be Ready")
		Eventually(func(ctx context.Context) error {
			return test.nvke.AssertControlPlaneNodesReady(ctx, test.cluster.ID, desired+1)
		}).WithContext(ctx).WithTimeout(test.timeouts.Provision).WithPolling(5 * time.Second).Should(Succeed())
		expectSameSharedMaterial(ctx, expectSucceed(test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true)))

		By(fmt.Sprintf("Returning the control plane to %d", desired))
		expectSucceed(test.nvke.UpdateControlPlaneDesiredCount(ctx, test.cluster.ID, desired))
		Eventually(func(ctx context.Context) error {
			return test.nvke.AssertControlPlaneNodesReady(ctx, test.cluster.ID, desired)
		}).WithContext(ctx).WithTimeout(test.timeouts.Provision).WithPolling(5 * time.Second).Should(Succeed())
		Expect(test.nvke.WaitForJoinedControlPlaneNodes(ctx, test.cluster.ID, desired)).To(Succeed())
		assertControlPlaneNodesReadyInTenant(ctx, test, desired)
		// Later specs count etcd mirror pods, which outlive the removed node briefly.
		tenantClient := expectSucceed(test.tenantClients.GetClient(ctx, test.cluster.Name))
		Eventually(func(ctx context.Context) error {
			var pods corev1.PodList
			if err := tenantClient.List(ctx, &pods,
				client.InNamespace(kubeSystemNamespace),
				client.MatchingLabels{"component": "etcd"},
			); err != nil {
				return fmt.Errorf("listing etcd mirror pods: %w", err)
			}
			if len(pods.Items) != desired {
				return fmt.Errorf("found %d etcd mirror pods, want %d", len(pods.Items), desired)
			}
			return nil
		}).WithContext(ctx).WithTimeout(5 * time.Minute).WithPolling(5 * time.Second).Should(Succeed())
	}, Label("lifecycle", "scale", "shared-material", "shared-material-failure"), NodeTimeout(45*time.Minute))
}

// oldestContainer returns the one of containers that Docker created first.
func oldestContainer(ctx context.Context, containers []string) (string, error) {
	command := exec.CommandContext(ctx, "docker", append([]string{"inspect", "--format", "{{.Created}}"}, containers...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		return "", commandError(command, err, output)
	}
	created := strings.Fields(string(output))
	if len(created) != len(containers) {
		return "", fmt.Errorf("docker inspect returned %d creation times for %d containers", len(created), len(containers))
	}
	oldest := -1
	var oldestAt time.Time
	for i, value := range created {
		at, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return "", fmt.Errorf("parsing the creation time of container %s: %w", containers[i], err)
		}
		if oldest < 0 || at.Before(oldestAt) {
			oldest, oldestAt = i, at
		}
	}
	return containers[oldest], nil
}

// nodeClock returns the time in a node's container, to the second.
func nodeClock(ctx context.Context, container string) (time.Time, error) {
	output, err := nodeOutput(ctx, container, "date", "+%s")
	if err != nil {
		return time.Time{}, err
	}
	seconds, err := strconv.ParseInt(string(bytes.TrimSpace(output)), 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing the clock of container %s: %w", container, err)
	}
	return time.Unix(seconds, 0), nil
}

// exportedSharedMaterialSince reports whether audit, a node agent's audit log,
// records an ExportSharedMaterial that succeeded at or after since.
func exportedSharedMaterialSince(audit []byte, since time.Time) bool {
	for line := range bytes.SplitSeq(audit, []byte{'\n'}) {
		var record struct {
			Time   time.Time `json:"time"`
			Method string    `json:"method"`
			Error  string    `json:"error"`
		}
		if json.Unmarshal(line, &record) != nil {
			continue
		}
		if record.Method == exportSharedMaterialMethod && record.Error == "nil" && !record.Time.Before(since) {
			return true
		}
	}
	return false
}
