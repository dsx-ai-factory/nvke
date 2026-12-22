// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	openapi_types "github.com/oapi-codegen/runtime/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/kube"
	"github.com/dsx-ai-factory/nvke/test/e2e/internal/nvke"
)

const (
	// nicoVMSBootstrapInputsCNIVersion is the OVN stream the pre-bootstrap
	// commands install, and so the cluster's CNI version.
	nicoVMSBootstrapInputsCNIVersion = "2.4.2"
	bootstrapFileMarker              = "/etc/nvke-e2e/bootstrap-file"
	bootstrapFileMarkerContent       = "written by bootstrapFiles\n"
	postBootstrapMarker              = "/etc/nvke-e2e/post-bootstrap"
	bootstrapMarkersContainer        = "read-bootstrap-markers"
	bootstrapMarkerAbsent            = "absent"
)

var machineImageGVK = schema.GroupVersionKind{Group: "internal.nvke.nvidia.com", Version: "v1", Kind: "MachineImage"}

// withNicoVMSBootstrapInputs moves the control plane and every worker pool
// from their release onto explicit bootstrap inputs. The iPXE script is left
// to fillNicoVMSIpxeScript, which reads it from the management cluster.
func withNicoVMSBootstrapInputs(spec *nvke.ClusterSpec) {
	spec.CNIPlugin = CNIPluginOVN
	spec.CNIVersion = nicoVMSBootstrapInputsCNIVersion
	if cp := spec.ControlPlane.Config; cp != nil {
		cp.Release = ""
		cp.BootstrapFiles = nicoVMSBootstrapFiles()
		cp.PreBootstrapCommands = nicoVMSPreBootstrapCommands(spec.KubernetesVersion, spec.CNIVersion)
		cp.PostBootstrapCommands = postBootstrapMarkerCommands("create")
	}
	for i := range spec.Workers {
		worker := &spec.Workers[i]
		worker.Release = ""
		worker.BootstrapFiles = nicoVMSBootstrapFiles()
		worker.PreBootstrapCommands = nicoVMSPreBootstrapCommands(spec.KubernetesVersion, spec.CNIVersion)
		worker.PostBootstrapCommands = postBootstrapMarkerCommands("create")
	}
}

func nicoVMSBootstrapFiles() []api.CloudInitFile {
	owner, permissions := "root:root", "0644"
	return []api.CloudInitFile{{Path: bootstrapFileMarker, Owner: &owner, Permissions: &permissions, Content: bootstrapFileMarkerContent}}
}

// nicoVMSPreBootstrapCommands installs what the nico-vms releases' runcmd
// installs, the same for the control plane and workers: the node agent, the kubeadm distribution, the SPIRE agent, the
// branch-built agent the lane serves, and the OVN packages.
func nicoVMSPreBootstrapCommands(kubernetesVersion, cniVersion string) []string {
	const install = "DEBIAN_FRONTEND=noninteractive apt-get install -y -o DPkg::Lock::Timeout=600 "
	return []string{
		"systemctl stop nvke-agent.service",
		"systemctl stop spire-agent.service",
		install + "nvke-agent nvke-kubeadm-distro-" + strings.TrimPrefix(kubernetesVersion, "v") + " spire-agent",
		`u=http://carbide-pxe.forge:18080/files/node-agent/nvke-agent; if curl -fsSL "$u" -o /tmp/nvke-agent; then ` +
			`install -m 0755 /tmp/nvke-agent /usr/local/bin/nvke-agent && /usr/local/bin/nvke-agent -version; ` +
			`else echo "local nvke-agent not available at $u; using image agent"; fi`,
		install + "nvke-cni-ovn-images-" + cniVersion + " nvke-cni-ovn-charts-" + cniVersion,
		"sysctl --system",
		"systemctl daemon-reload",
	}
}

func postBootstrapMarkerCommands(revision string) []string {
	return []string{fmt.Sprintf("echo %s > %s", revision, postBootstrapMarker)}
}

// fillNicoVMSIpxeScript sets the iPXE script of the control plane and every
// worker pool without a release to the one the installed nico-vms
// MachineImage carries, which the lane has pointed at the image it serves.
func (t *tenantTest) fillNicoVMSIpxeScript(ctx context.Context) {
	GinkgoHelper()

	image := &unstructured.Unstructured{}
	image.SetGroupVersionKind(machineImageGVK)
	Expect(t.k8sClient.Get(ctx, client.ObjectKey{Name: nicoVMSRelease}, image)).To(Succeed(), "should read MachineImage %s", nicoVMSRelease)
	script, found, err := unstructured.NestedString(image.Object, "spec", "nico", "ipxeScript")
	Expect(err).NotTo(HaveOccurred())
	Expect(found).To(BeTrue(), "MachineImage %s should carry spec.nico.ipxeScript", nicoVMSRelease)
	if cp := t.spec.ControlPlane.Config; cp != nil && cp.Release == "" {
		cp.IpxeScript = script
	}
	for i := range t.spec.Workers {
		if t.spec.Workers[i].Release == "" {
			t.spec.Workers[i].IpxeScript = script
		}
	}
}

// validateBootstrapInputs provisions the control plane and a worker pool from
// explicit bootstrap inputs and scales the pool. It then replaces the pool's
// nodes after a change to them, after a move onto a release, and after a move
// back, and rolls the control plane through the same changes.
func validateBootstrapInputs(test *tenantTest) {
	var explicit api.NicoNodePoolProvider
	var explicitControlPlane api.NicoControlPlaneProvider

	It("provisions the control plane from its bootstrap inputs", func(ctx context.Context) {
		nico := expectControlPlaneNico(ctx, test)
		Expect(nico.Release).To(BeEmpty(), "control plane should have no release")
		Expect(nico.IpxeScript).NotTo(BeEmpty(), "control plane should have an iPXE script")
		explicitControlPlane = nico

		expectBootstrapMarkers(ctx, test, expectControlPlaneNodeNames(ctx, test), bootstrapFileMarkerContent, "create\n")
	}, Label("lifecycle", "bootstrap-inputs"), NodeTimeout(10*time.Minute))

	It("provisions the worker pool from its bootstrap inputs", func(ctx context.Context) {
		pool := expectWorkerPool(ctx, test)
		Expect(pool.Nico).NotTo(BeNil(), "worker pool should be a NICo pool")
		Expect(pool.Nico.Release).To(BeEmpty(), "worker pool should have no release")
		Expect(pool.Nico.IpxeScript).NotTo(BeEmpty(), "worker pool should have an iPXE script")
		explicit = *pool.Nico

		expectBootstrapMarkers(ctx, test, expectNodePoolNodeNames(ctx, test, pool.ID), bootstrapFileMarkerContent, "create\n")
	}, Label("lifecycle", "bootstrap-inputs"), NodeTimeout(10*time.Minute))

	validateNodePoolScale(test, func() {
		It("provisions the scaled-up node from the bootstrap inputs", func(ctx context.Context) {
			expectBootstrapMarkers(ctx, test, expectNodePoolNodeNames(ctx, test, expectWorkerPool(ctx, test).ID), bootstrapFileMarkerContent, "create\n")
		}, Label("lifecycle", "bootstrap-inputs", "scale"), NodeTimeout(10*time.Minute))
	})

	It("provisions replacement nodes from changed bootstrap inputs", func(ctx context.Context) {
		post := postBootstrapMarkerCommands("update")
		replaceWorkerPoolNodes(ctx, test, api.NicoNodePoolProviderUpdate{PostBootstrapCommands: &post})
		expectBootstrapMarkers(ctx, test, expectNodePoolNodeNames(ctx, test, expectWorkerPool(ctx, test).ID), bootstrapFileMarkerContent, "update\n")
	}, Label("lifecycle", "bootstrap-inputs", "replacement"), NodeTimeout(time.Hour))

	It("provisions replacement nodes from a release", func(ctx context.Context) {
		release, ipxeScript := nicoVMSRelease, ""
		replaceWorkerPoolNodes(ctx, test, api.NicoNodePoolProviderUpdate{
			Release:               &release,
			IpxeScript:            &ipxeScript,
			BootstrapFiles:        &[]api.CloudInitFile{},
			PreBootstrapCommands:  &[]string{},
			PostBootstrapCommands: &[]string{},
		})
		pool := expectWorkerPool(ctx, test)
		Expect(pool.Nico.Release).To(Equal(nicoVMSRelease))
		Expect(pool.Nico.IpxeScript).To(BeEmpty())
		expectBootstrapMarkers(ctx, test, expectNodePoolNodeNames(ctx, test, pool.ID), bootstrapMarkerAbsent+"\n", bootstrapMarkerAbsent+"\n")
	}, Label("lifecycle", "bootstrap-inputs", "replacement"), NodeTimeout(time.Hour))

	It("provisions replacement nodes back from bootstrap inputs", func(ctx context.Context) {
		Expect(explicit.IpxeScript).NotTo(BeEmpty(), "the first spec should have recorded the pool's bootstrap inputs")
		release, post := "", postBootstrapMarkerCommands("restore")
		replaceWorkerPoolNodes(ctx, test, api.NicoNodePoolProviderUpdate{
			Release:               &release,
			IpxeScript:            &explicit.IpxeScript,
			BootstrapFiles:        &explicit.BootstrapFiles,
			PreBootstrapCommands:  &explicit.PreBootstrapCommands,
			PostBootstrapCommands: &post,
		})
		pool := expectWorkerPool(ctx, test)
		Expect(pool.Nico.Release).To(BeEmpty())
		expectBootstrapMarkers(ctx, test, expectNodePoolNodeNames(ctx, test, pool.ID), bootstrapFileMarkerContent, "restore\n")
	}, Label("lifecycle", "bootstrap-inputs", "replacement"), NodeTimeout(time.Hour))

	It("rolls the control plane when its bootstrap inputs change", func(ctx context.Context) {
		post := postBootstrapMarkerCommands("update")
		rollControlPlane(ctx, test, api.NicoControlPlaneProviderUpdate{PostBootstrapCommands: &post})
		expectBootstrapMarkers(ctx, test, expectControlPlaneNodeNames(ctx, test), bootstrapFileMarkerContent, "update\n")
	}, Label("lifecycle", "bootstrap-inputs", "rollout"), NodeTimeout(time.Hour))

	It("rolls the control plane onto a release", func(ctx context.Context) {
		before := expectSucceed(test.nvke.GetClusterControlPlane(ctx, test.cluster.ID)).Config.ConfigurationID
		Expect(before).NotTo(Equal(uuid.Nil), "control plane should have a persisted configuration revision")
		release, ipxeScript := nicoVMSRelease, ""
		rollControlPlane(ctx, test, api.NicoControlPlaneProviderUpdate{
			Release:               &release,
			IpxeScript:            &ipxeScript,
			BootstrapFiles:        &[]api.CloudInitFile{},
			PreBootstrapCommands:  &[]string{},
			PostBootstrapCommands: &[]string{},
		})
		after := expectSucceed(test.nvke.GetClusterControlPlane(ctx, test.cluster.ID))
		Expect(after.Config.ConfigurationID).NotTo(Equal(uuid.Nil))
		Expect(after.Config.ConfigurationID).NotTo(Equal(before), "changing the release should create a new configuration revision")
		Expect(after.Config.Nico).NotTo(BeNil())
		nico := after.Config.Nico
		Expect(nico.Release).To(Equal(nicoVMSRelease))
		Expect(nico.IpxeScript).To(BeEmpty())
		expectBootstrapMarkers(ctx, test, expectControlPlaneNodeNames(ctx, test), bootstrapMarkerAbsent+"\n", bootstrapMarkerAbsent+"\n")
	}, Label("lifecycle", "bootstrap-inputs", "rollout"), NodeTimeout(time.Hour))

	It("rolls the control plane back onto bootstrap inputs", func(ctx context.Context) {
		Expect(explicitControlPlane.IpxeScript).NotTo(BeEmpty(), "the first spec should have recorded the control plane's bootstrap inputs")
		release, post := "", postBootstrapMarkerCommands("restore")
		rollControlPlane(ctx, test, api.NicoControlPlaneProviderUpdate{
			Release:               &release,
			IpxeScript:            &explicitControlPlane.IpxeScript,
			BootstrapFiles:        &explicitControlPlane.BootstrapFiles,
			PreBootstrapCommands:  &explicitControlPlane.PreBootstrapCommands,
			PostBootstrapCommands: &post,
		})
		Expect(expectControlPlaneNico(ctx, test).Release).To(BeEmpty())
		expectBootstrapMarkers(ctx, test, expectControlPlaneNodeNames(ctx, test), bootstrapFileMarkerContent, "restore\n")
	}, Label("lifecycle", "bootstrap-inputs", "rollout"), NodeTimeout(time.Hour))
}

// rollControlPlane patches the control plane's NICo settings and waits for
// every control-plane node to be replaced by one Ready in the tenant API.
func rollControlPlane(ctx context.Context, test *tenantTest, nico api.NicoControlPlaneProviderUpdate) {
	GinkgoHelper()

	oldNodeIDs := expectSucceed(test.nvke.ControlPlaneNodeIDs(ctx, test.cluster.ID))

	By("Patching the nico settings of the control plane")
	expectSucceed(test.nvke.UpdateControlPlaneNico(ctx, test.cluster.ID, nico))

	By("Waiting for the control plane to roll onto new nodes")
	Expect(test.nvke.WaitForControlPlaneNodesRolled(ctx, test.cluster.ID, len(oldNodeIDs), oldNodeIDs, test.timeouts.Provision)).
		To(Succeed(), "control plane should roll onto replacement nodes")

	By("Waiting for the tenant API to answer through the control-plane VIP")
	assertControlPlaneNodesReadyInTenant(ctx, test, len(oldNodeIDs))
}

func expectControlPlaneNico(ctx context.Context, test *tenantTest) api.NicoControlPlaneProvider {
	GinkgoHelper()

	controlPlane := expectSucceed(test.nvke.GetClusterControlPlane(ctx, test.cluster.ID))
	Expect(controlPlane.Config.Nico).NotTo(BeNil(), "control plane should have NICo settings")
	return *controlPlane.Config.Nico
}

func expectControlPlaneNodeNames(ctx context.Context, test *tenantTest) []string {
	GinkgoHelper()

	names := expectSucceed(test.nvke.ControlPlaneNodeNames(ctx, test.cluster.ID))
	Expect(names).NotTo(BeEmpty(), "control plane should have nodes")
	return names
}

func expectNodePoolNodeNames(ctx context.Context, test *tenantTest, nodePoolID openapi_types.UUID) []string {
	GinkgoHelper()

	nodes := expectSucceed(test.nvke.ListNodePoolNodes(ctx, nodePoolID))
	Expect(nodes).NotTo(BeEmpty(), "node pool should have nodes")
	names := make([]string, 0, len(nodes))
	for _, node := range nodes {
		names = append(names, node.Name)
	}
	return names
}

// replaceWorkerPoolNodes patches the worker pool's NICo settings, deletes its
// nodes once the pool has moved to a new node set, and waits for every node to
// be replaced by a Ready one. NVKE does not replace a worker pool's active nodes
// itself.
func replaceWorkerPoolNodes(ctx context.Context, test *tenantTest, nico api.NicoNodePoolProviderUpdate) {
	GinkgoHelper()

	pool := expectWorkerPool(ctx, test)
	Expect(pool.CurrentNodeSetID).NotTo(BeNil(), "worker pool should have a current node set")
	previousNodeSetID := *pool.CurrentNodeSetID
	oldNodeIDs := expectNodeIDs(ctx, test, pool.ID)

	By(fmt.Sprintf("Patching the nico settings of worker pool %s", pool.Name))
	expectSucceed(test.nvke.UpdateNodePoolNico(ctx, pool.ID, nico))

	By(fmt.Sprintf("Waiting for worker pool %s to move to a new node set", pool.Name))
	Eventually(func(g Gomega) {
		current, _, err := test.nvke.GetNodePool(ctx, pool.ID)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(current).NotTo(BeNil())
		g.Expect(current.CurrentNodeSetID).NotTo(BeNil())
		g.Expect(*current.CurrentNodeSetID).NotTo(Equal(previousNodeSetID))
	}).WithContext(ctx).WithTimeout(5*time.Minute).WithPolling(5*time.Second).Should(Succeed(), "worker pool should get a new node set")

	for nodeID := range oldNodeIDs {
		By(fmt.Sprintf("Deleting node %s of worker pool %s", nodeID, pool.Name))
		Expect(test.nvke.DeleteNode(ctx, nodeID)).To(Succeed(), "should delete the old worker node")
	}

	By(fmt.Sprintf("Waiting for worker pool %s to provision replacement nodes", pool.Name))
	Expect(test.nvke.WaitForNodePoolNodesRolled(ctx, pool.ID, pool.DesiredNodeCount, oldNodeIDs, test.timeouts.Provision)).
		To(Succeed(), "worker pool should provision replacement nodes")
}

// expectBootstrapMarkers requires every named node to hold the bootstrap file
// and post-bootstrap markers with the given contents, "absent\n" for one that
// should not exist.
func expectBootstrapMarkers(ctx context.Context, test *tenantTest, nodeNames []string, file, post string) {
	GinkgoHelper()

	adminClient := expectSucceed(test.tenantClients.GetAdminClient(ctx, test.cluster.Name))
	for _, nodeName := range nodeNames {
		By("Reading the bootstrap markers on " + nodeName)
		markers := expectSucceed(readBootstrapMarkers(ctx, adminClient, nodeName))
		Expect(markers).To(Equal(file+post), "node %s bootstrap markers", nodeName)
	}
}

// readBootstrapMarkers returns the contents of the two markers on the node,
// each "absent\n" when it does not exist.
func readBootstrapMarkers(ctx context.Context, adminClient client.Client, nodeName string) (string, error) {
	hostPathType := corev1.HostPathDirectory
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "e2e-bootstrap-markers-",
			Namespace:    corev1.NamespaceDefault,
		},
		Spec: corev1.PodSpec{
			NodeName:      nodeName,
			RestartPolicy: corev1.RestartPolicyNever,
			Tolerations: []corev1.Toleration{{
				Operator: corev1.TolerationOpExists,
			}},
			Containers: []corev1.Container{{
				Name:    bootstrapMarkersContainer,
				Image:   kube.KubectlImage,
				Command: []string{"/bin/sh", "-ec"},
				Args: []string{fmt.Sprintf(`
for f in /host%s /host%s; do
  if [ -e "$f" ]; then cat "$f"; else echo %s; fi
done > /dev/termination-log
`, bootstrapFileMarker, postBootstrapMarker, bootstrapMarkerAbsent)},
				VolumeMounts: []corev1.VolumeMount{{
					Name:      "host-etc",
					MountPath: "/host/etc",
					ReadOnly:  true,
				}},
			}},
			Volumes: []corev1.Volume{{
				Name: "host-etc",
				VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
					Path: "/etc",
					Type: &hostPathType,
				}},
			}},
		},
	}

	_, markers, err := kube.RunPod(ctx, adminClient, pod, bootstrapMarkersContainer, 2*time.Minute)
	if err != nil {
		return "", fmt.Errorf("reading bootstrap markers on %s: %w", nodeName, err)
	}
	return markers, nil
}
