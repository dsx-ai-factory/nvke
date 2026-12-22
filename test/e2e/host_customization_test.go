// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/config"
)

const (
	hostCustomizationPath    = "/etc/nvke-e2e/host-customization.conf"
	hostCustomizationWritten = "test-stage=written"
	hostCustomizationEdited  = "test-stage=edited-before-kubeadm"
	hostCustomizationMarker  = "/etc/nvke-e2e/ran-before-kubeadm"
)

// validateHostCustomization checks a cluster created with hostCustomizationFixture as its
// controlPlaneConfig.hostCustomization:
//   - the NVKE API returns the same value
//   - the file holds the command's edit so the file was written before the command ran
//   - the command ran before kubeadm since its first run fails if /etc/kubernetes/admin.conf exists, and it leaves a marker
//     so that a rerun after a join retry skips that check and still succeeds
func validateHostCustomization(test *tenantTest) {
	cfg, err := config.Load(cfgPath)
	Expect(err).NotTo(HaveOccurred(), "load e2e configuration")
	if cfg.Lifecycle.ReuseCluster != "" {
		return
	}

	It("reports the host customization and applies it on every control-plane node", func(ctx context.Context) {
		By("Reading the control-plane config back from the API")
		controlPlane := expectSucceed(test.nvke.GetClusterControlPlane(ctx, test.cluster.ID))
		Expect(controlPlane.Config.HostCustomization).To(Equal(hostCustomizationFixture()))

		names := expectSucceed(test.nvke.ControlPlaneNodeNames(ctx, test.cluster.ID))
		Expect(names).To(HaveLen(test.spec.ControlPlane.Config.DesiredCount))

		for _, name := range names {
			By("Reading " + hostCustomizationPath + " on " + name)
			container := expectSucceed(nodeContainerName(ctx, name))

			content := expectSucceed(agentDockerOutput(ctx, "exec", container, "cat", hostCustomizationPath))
			Expect(content).To(Equal(hostCustomizationEdited), "node %s", name)
		}
	}, Label("lifecycle", "cp-controller", "host-customization"), NodeTimeout(5*time.Minute))
}

func hostCustomizationFixture() *api.HostCustomization {
	return &api.HostCustomization{
		PreBootstrap: &api.HostCustomizationStep{
			Files: []api.HostCustomizationFile{{
				Path:        hostCustomizationPath,
				Content:     hostCustomizationWritten + "\n",
				Owner:       "root:root",
				Permissions: "0644",
			}},
			Commands: []string{
				"test -e " + hostCustomizationMarker + " || { test ! -e /etc/kubernetes/admin.conf && touch " +
					hostCustomizationMarker + "; } && sed -i 's/" + hostCustomizationWritten + "/" +
					hostCustomizationEdited + "/' " + hostCustomizationPath,
			},
		},
	}
}
