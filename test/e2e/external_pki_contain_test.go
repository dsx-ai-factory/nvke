// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"errors"
	"net"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/nvke"
)

// containRemoteScript is found from this file, not the working directory: the suite
// does not run from test/e2e in CI.
func containRemoteScript() string {
	GinkgoHelper()
	_, file, _, ok := runtime.Caller(0)
	Expect(ok).To(BeTrue(), "cannot locate the break-glass script")
	return filepath.Join(filepath.Dir(file), "..", "..", "agent", "scripts", "nvke-contain-remote.sh")
}

// The break-glass scripts contain a real control-plane node, and the node stays
// contained. The cluster is deleted afterwards, which also shows that a contained
// cluster can be torn down.
var _ = Describe("External PKI node containment", Serial, Label("external-pki", "external-pki-contain"), func() {
	It("contains a control-plane node with the break-glass scripts", func(ctx context.Context) {
		test := expectSucceed(setupTenantTest(ctx, expectSucceed(configuredManagement()), nvke.Options{
			Provision: 20 * time.Minute, Delete: 5 * time.Minute, Poll: 5 * time.Second,
		}))
		DeferCleanup(func(ctx context.Context) {
			if test.cluster != nil {
				Expect(test.nvke.DeleteCluster(ctx, test.cluster.ID)).To(Succeed())
				Expect(test.nvke.WaitForClusterDeleted(ctx, test.cluster.ID)).To(Succeed())
			}
		}, NodeTimeout(10*time.Minute))
		spec := capdSpec(test.cfg, clusterNamePrefix+"-pki-contain", clusterShape{
			controlPlaneConfig: &nvke.ControlPlaneConfigSpec{DesiredCount: 1},
			certificateSigner:  api.CertificateAuthoritySignerVault,
		})
		spec.ControlPlane.ControlPlaneVIP = expectSucceed(test.availableControlPlaneVIP(ctx, preferredControlPlaneVIP(spec.Backend)))
		test.spec = spec
		test.cluster = expectSucceed(test.nvke.CreateCluster(ctx, spec))
		test.cluster = expectSucceed(test.nvke.WaitForClusterReady(ctx, test.cluster.ID))

		nodes := expectSucceed(test.nvke.ListClusterNodesByControlPlane(ctx, test.cluster.ID, true))
		Expect(nodes).To(HaveLen(1))
		container := expectSucceed(nodeContainerName(ctx, nodes[0].Name))
		restConfig := expectSucceed(test.tenantClients.AdminRESTConfig(ctx, test.cluster.Name))
		address := expectSucceed(hostPort(restConfig.Host))

		// A second run proves the scripts are safe to repeat on a real node.
		for run := 1; run <= 2; run++ {
			command := exec.CommandContext(ctx, "bash", containRemoteScript(), "docker", container)
			output, err := command.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), "run %d:\n%s", run, output)
			Expect(string(output)).To(ContainSubstring("all 1 node(s) contained"), "run %d", run)
		}

		// systemctl is-enabled exits non-zero for a masked unit, so only its output counts.
		enabled, _ := containNodeExec(ctx, container, "systemctl", "is-enabled", "kubelet")
		Expect(enabled).To(Equal("masked"))
		for _, name := range []string{"kube-apiserver", "etcd"} {
			ids, err := containNodeExec(ctx, container, "crictl", "ps", "--label", "io.kubernetes.container.name="+name, "-q")
			Expect(err).NotTo(HaveOccurred())
			Expect(ids).To(BeEmpty(), "%s containers are still running", name)
		}
		Eventually(func() error {
			conn, err := net.DialTimeout("tcp", address, 3*time.Second)
			if err == nil {
				_ = conn.Close()
				return errors.New("the API server still accepts connections")
			}
			return nil
		}).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(2 * time.Second).Should(Succeed())
	}, NodeTimeout(40*time.Minute))
})

// containNodeExec runs a command in a CAPD node container and returns its trimmed output.
func containNodeExec(ctx context.Context, container string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, "docker", append([]string{"exec", container}, args...)...)
	output, err := command.CombinedOutput()
	return strings.TrimSpace(string(output)), err
}
