// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Cluster and node pool journey through the Cluster Service tenant and operator APIs.
// The catalog fixtures and the infrastructure kind check are specific to CAPD.

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/api"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/authtoken"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/kube"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/mgmtns"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/nvke"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/tenantauth"
)

type serviceCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason"`
	Message            string `json:"message"`
	ObservedGeneration int64  `json:"observed_generation"`
}

type releaseView struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type poolView struct {
	Name            string      `json:"name"`
	ID              uuid.UUID   `json:"id"`
	ReadyReplicas   int         `json:"ready_replicas"`
	CurrentRelease  releaseView `json:"current_release"`
	UpdatedReplicas *int        `json:"updated_replicas"`
}

// Only the public fields observed by this journey. In particular, metadata.uid
// identifies the service object and status.id identifies the backing controller cluster.
type clusterView struct {
	serviceIdentity
	Spec struct {
		ControlPlaneClass string `json:"control_plane_class"`
		Release           struct {
			Channel struct {
				Name string `json:"name"`
			} `json:"channel"`
		} `json:"release"`
		NodePools []struct {
			Name     string `json:"name"`
			Replicas int    `json:"replicas"`
		} `json:"node_pools"`
	} `json:"spec"`
	Status struct {
		ID                 string             `json:"id"`
		ObservedGeneration int64              `json:"observed_generation"`
		CurrentRelease     releaseView        `json:"current_release"`
		NodePools          []poolView         `json:"node_pools"`
		Conditions         []serviceCondition `json:"conditions"`
	} `json:"status"`
}

// pool fails g unless the cluster reports the named pool.
func (v clusterView) pool(g Gomega, name string) poolView {
	index := slices.IndexFunc(v.Status.NodePools, func(p poolView) bool { return p.Name == name })
	g.Expect(index).To(BeNumerically(">=", 0), "pool %s missing: %+v", name, v.Status.NodePools)
	return v.Status.NodePools[index]
}

// ready fails g unless the cluster's Ready condition is True.
func (v clusterView) ready(g Gomega) serviceCondition {
	index := slices.IndexFunc(v.Status.Conditions, func(c serviceCondition) bool { return c.Type == "Ready" })
	g.Expect(index).To(BeNumerically(">=", 0), "Ready condition missing: %+v", v.Status.Conditions)
	ready := v.Status.Conditions[index]
	g.Expect(ready.Status).To(Equal("True"), "%s: %s", ready.Reason, ready.Message)
	return ready
}

var _ = Describe("Cluster Service on CAPD", Ordered, ContinueOnFailure, Serial, Label("cluster-service"), func() {
	var (
		operatorAPI, tenantAPI                         clusterServiceClient
		nvkeController                                 *nvke.Client
		managementClient                               client.Client
		restConfig                                     *rest.Config
		cfg                                            config.Config
		clusterName, clusterPath                       string
		controllerClusterName                          string
		controllerClusterID                            uuid.UUID
		catalogPaths                                   []string
		controlPlaneClass, releaseChannel, nodeProfile serviceItem
		nodeProfileSpec                                struct {
			Profile         string `json:"profile"`
			Tag             string `json:"tag"`
			Architecture    string `json:"architecture"`
			OperatingSystem struct {
				Family  string `json:"family"`
				Version string `json:"version"`
			} `json:"operating_system"`
		}
		anySpecFailed     bool
		controllerCluster *api.Cluster
		workloadClients   *kube.TenantClientFactory
		clusterReady      bool
	)
	const (
		provisionTimeout = 15 * time.Minute
		removeTimeout    = 10 * time.Minute
		pollInterval     = 2 * time.Second
		workerPoolName   = "workers"
		extraPoolName    = "extra"
		// This label marks a node for termination. The NVKE controller then drains and removes it.
		terminateLabel    = "nvke.nvidia.com/terminate"
		revisedProfileTag = defaultKubernetesVersion + "-r2"
	)

	// eventuallyCluster retries check against the tenant API view of the cluster.
	eventuallyCluster := func(ctx context.Context, timeout time.Duration, check func(g Gomega, view clusterView)) {
		GinkgoHelper()
		Eventually(func(g Gomega, ctx context.Context) {
			var view clusterView
			_, err := tenantAPI.request(ctx, http.MethodGet, clusterPath, nil, "", http.StatusOK, &view)
			g.Expect(err).NotTo(HaveOccurred())
			check(g, view)
		}).WithContext(ctx).WithTimeout(timeout).WithPolling(pollInterval).Should(Succeed())
	}
	// waitForPoolReady waits for the tenant API to report the pool on the release with the Ready count.
	waitForPoolReady := func(ctx context.Context, name, release string, ready int) uuid.UUID {
		GinkgoHelper()
		var id uuid.UUID
		eventuallyCluster(ctx, provisionTimeout, func(g Gomega, view clusterView) {
			pool := view.pool(g, name)
			g.Expect(pool.CurrentRelease.Name).To(Equal(release))
			g.Expect(pool.ReadyReplicas).To(Equal(ready), "pool status: %+v", pool)
			g.Expect(pool.ID).NotTo(Equal(uuid.Nil))
			view.ready(g)
			id = pool.ID
		})
		return id
	}
	// waitForNodesReadyInWorkload waits for the control-plane node and the named workers to be Ready in the workload API.
	waitForNodesReadyInWorkload := func(ctx context.Context, timeout time.Duration, workerNames ...string) {
		GinkgoHelper()
		var workloadClient client.Client
		Eventually(func(ctx context.Context) error {
			var err error
			workloadClient, err = workloadClients.GetClient(ctx, controllerCluster.Name)
			return err
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(time.Second).Should(Succeed())
		Eventually(func(ctx context.Context) error {
			names, err := nvkeController.ControlPlaneNodeNames(ctx, controllerCluster.ID)
			if err != nil {
				return err
			}
			if len(names) != 1 {
				return fmt.Errorf("NVKE controller reports %d control-plane nodes, want 1", len(names))
			}
			return workloadNodesReady(ctx, workloadClient, append(names, workerNames...))
		}).WithContext(ctx).WithTimeout(timeout).WithPolling(pollInterval).
			Should(Succeed(), "the control-plane node and workers should be Ready in the workload API")
	}
	// waitForWorkersReady waits for the pool to hold exactly count nodes, all Ready in the workload API.
	waitForWorkersReady := func(ctx context.Context, poolID uuid.UUID, count int) []api.Node {
		GinkgoHelper()
		Expect(nvkeController.WaitForProvisionedNodeCount(ctx, poolID, count)).To(Succeed())
		nodes := expectSucceed(nvkeController.ListNodePoolNodes(ctx, poolID))
		Expect(nodes).To(HaveLen(count), "nodes in pool %s", poolID)
		names := make([]string, len(nodes))
		ids := make([]string, len(nodes))
		for i, node := range nodes {
			names[i] = node.Name
			ids[i] = node.Name + " " + node.ID.String()
		}
		AddReportEntry("NVKE controller nodes in pool "+poolID.String(), strings.Join(ids, "\n"))
		waitForNodesReadyInWorkload(ctx, 5*time.Minute, names...)
		return nodes
	}
	// labelForTermination labels a worker in the workload cluster, which is how a break-fix system asks the NVKE controller to drain and remove it.
	labelForTermination := func(ctx context.Context, name, reason string) {
		GinkgoHelper()
		workload := expectSucceed(workloadClients.GetClient(ctx, controllerCluster.Name))
		var node corev1.Node
		Expect(workload.Get(ctx, client.ObjectKey{Name: name}, &node)).To(Succeed())
		labeled := node.DeepCopy()
		if labeled.Labels == nil {
			labeled.Labels = map[string]string{}
		}
		labeled.Labels[terminateLabel] = reason
		Expect(workload.Patch(ctx, labeled, client.MergeFrom(&node))).To(Succeed())
	}
	waitUntilGoneFromWorkload := func(ctx context.Context, name string) {
		GinkgoHelper()
		workload := expectSucceed(workloadClients.GetClient(ctx, controllerCluster.Name))
		Eventually(func(g Gomega, ctx context.Context) {
			var nodes corev1.NodeList
			g.Expect(workload.List(ctx, &nodes)).To(Succeed())
			g.Expect(nodes.Items).NotTo(ContainElement(HaveField("Name", name)))
		}).WithContext(ctx).WithTimeout(removeTimeout).WithPolling(pollInterval).Should(Succeed())
	}
	deleteCluster := func(ctx context.Context) {
		GinkgoHelper()
		By("deleting tenant cluster " + clusterName + " and waiting for it to disappear")
		Expect(tenantAPI.deleteAndWait(ctx, clusterPath, pollInterval)).To(Succeed())
		clusterPath = ""
		if controllerClusterID != uuid.Nil {
			Expect(nvkeController.WaitForClusterDeleted(ctx, controllerClusterID)).To(Succeed())
		}
		if controllerClusterName != "" {
			By("verifying the admin kubeconfig Secret disappeared")
			Eventually(func(ctx context.Context) error {
				return tenantauth.AssertAdminKubeconfigDeleted(ctx, managementClient, controllerClusterName)
			}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(pollInterval).Should(Succeed())
		}
	}

	BeforeAll(func(ctx SpecContext) {
		cfg = expectSucceed(config.Load(cfgPath))
		Expect(cfg.Lifecycle.SkipDelete).To(BeFalse(), "cluster-service requires cleanup")
		Expect(cfg.Lifecycle.ReuseCluster).To(BeEmpty(), "cluster-service requires a new cluster")
		restConfig = expectSucceed(kube.RESTConfig(cfg.Kube.Kubeconfig, cfg.Kube.Context))
		clientset := expectSucceed(kubernetes.NewForConfig(restConfig))
		newAPIClient := func(surface, audience string) clusterServiceClient {
			forwarder := expectSucceed(kube.SharedServiceForwarder(restConfig, cfg.ClusterService.Namespace, "cluster-service-"+surface+"-api", "http"))
			tokens := expectSucceed(authtoken.New(clientset, authtoken.Options{
				Namespace: cfg.ClusterService.Namespace, ServiceAccount: "cluster-service-e2e-" + surface, Audience: audience,
			}))
			return clusterServiceClient{baseURL: forwarder.BaseURL(), httpClient: forwarder.HTTPClient(), tokens: tokens}
		}
		operatorAPI = newAPIClient("operator", "operator.nvke.nvidia.com")
		tenantAPI = newAPIClient("tenant", "nvke.nvidia.com")

		By("verifying the tenant and operator APIs reject anonymous requests")
		expectUnauthorized := func(anonymous clusterServiceClient, path string) {
			GinkgoHelper()
			anonymous.tokens = nil
			_, err := anonymous.request(ctx, http.MethodGet, path, nil, "", http.StatusUnauthorized, nil)
			Expect(err).NotTo(HaveOccurred(), "anonymous GET %s must return 401", path)
		}
		expectUnauthorized(tenantAPI, "/v1/clusters")
		expectUnauthorized(operatorAPI, "/v1/cluster-releases")

		clusterName = "e2e-svc-" + uuid.NewString()[:8]
		By("publishing the CAPD offering through the operator API")
		publishedByCollection := make(map[string]serviceIdentity)
		for _, resource := range capdCatalog(clusterName) {
			created, path, err := operatorAPI.create(ctx, resource.collection, resource.name, resource.spec)
			if path != "" {
				catalogPaths = append(catalogPaths, path)
			}
			Expect(err).NotTo(HaveOccurred())
			publishedByCollection[resource.collection] = created
		}

		By("finding the published offerings in the tenant catalog")
		findInTenantCatalog := func(collection string) serviceItem {
			GinkgoHelper()
			want := publishedByCollection[collection]
			item := expectSucceed(tenantAPI.listedResource(ctx, collection, want.Metadata.UID))
			Expect(item.Metadata).To(Equal(want.Metadata))
			return item
		}
		controlPlaneClass = findInTenantCatalog("/v1/control-plane-classes")
		releaseChannel = findInTenantCatalog("/v1/cluster-release-channels")
		nodeProfile = findInTenantCatalog("/v1/node-profiles")
		Expect(json.Unmarshal(nodeProfile.Spec, &nodeProfileSpec)).To(Succeed())
	}, NodeTimeout(time.Minute))

	AfterEach(func(ctx SpecContext) {
		if CurrentSpecReport().Failed() {
			anySpecFailed = true
			if controllerClusterID != uuid.Nil {
				AddReportEntry("NVKE controller node diagnostics", string(nvkeController.CollectNodeDiagnostics(ctx, controllerClusterID)))
			}
		}
	}, NodeTimeout(time.Minute))

	It("discovers the published control-plane and worker offerings", Label("catalog-discovery"), func(ctx SpecContext) {
		checkDetail := func(collection string, listed serviceItem) {
			GinkgoHelper()
			var detail serviceItem
			_, err := tenantAPI.request(ctx, http.MethodGet, collection+"/"+listed.Metadata.Name, nil, "", http.StatusOK, &detail)
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.Metadata).To(Equal(listed.Metadata))
			Expect(string(detail.Spec)).To(MatchJSON(string(listed.Spec)))
		}
		checkDetail("/v1/control-plane-classes", controlPlaneClass)
		checkDetail("/v1/cluster-release-channels", releaseChannel)
		checkDetail("/v1/node-profiles", nodeProfile)
		var classSpec struct {
			ControlPlane struct {
				Replicas int `json:"replicas"`
			} `json:"control_plane"`
		}
		Expect(json.Unmarshal(controlPlaneClass.Spec, &classSpec)).To(Succeed())
		Expect(classSpec.ControlPlane.Replicas).To(Equal(1))
		var channelSpec struct {
			DefaultVersion string `json:"default_version"`
		}
		Expect(json.Unmarshal(releaseChannel.Spec, &channelSpec)).To(Succeed())
		Expect(channelSpec.DefaultVersion).To(Equal(defaultKubernetesVersion))
		Expect(nodeProfileSpec.Profile).To(Equal(clusterName))
		Expect(nodeProfileSpec.Tag).To(Equal(defaultKubernetesVersion))
		Expect(nodeProfileSpec.Architecture).To(Equal(runtime.GOARCH))
		Expect(nodeProfileSpec.OperatingSystem.Family).To(Equal("ubuntu"))
		Expect(nodeProfileSpec.OperatingSystem.Version).To(Equal("24.04"))
	}, SpecTimeout(time.Minute))

	It("creates, lists and views a cluster with a Ready control-plane node and worker", Label("create-and-view"), func(ctx SpecContext) {
		By("verifying the NVKE controller requires authentication")
		status, _, _ := authnListClusters(ctx, authnClient(restConfig, nil))
		Expect(status).To(Equal(http.StatusUnauthorized), "anonymous GET /api/clusters")

		managementClient = expectSucceed(kube.RuntimeClient(restConfig))
		nvkeController = expectSucceed(nvke.NewClient(ctx, restConfig, nvke.Options{Provision: provisionTimeout, Delete: removeTimeout, Poll: pollInterval}))

		By("creating tenant cluster " + clusterName)
		created, path, createErr := tenantAPI.create(ctx, "/v1/clusters", clusterName, map[string]any{
			"cluster_network": map[string]any{
				"pods":     map[string][]string{"cidr_blocks": {"10.244.0.0/16"}},
				"services": map[string][]string{"cidr_blocks": {"10.96.0.0/12"}},
			},
			"release":             map[string]any{"channel": map[string]string{"name": releaseChannel.Metadata.Name}},
			"control_plane_class": controlPlaneClass.Metadata.Name,
			// A pool requires a VPC ID in the tenant API. CAPD uses the Docker network.
			"network": map[string]string{"vpc_id": uuid.NewString()},
			"node_pools": []map[string]any{{
				"name":          workerPoolName,
				"instance_type": capdInstanceType,
				"replicas":      1,
				"node_profile":  nodeProfileSpec.Profile + ":" + nodeProfileSpec.Tag,
			}},
		})
		clusterPath = path
		Expect(createErr).NotTo(HaveOccurred())
		AddReportEntry("Tenant cluster UID", created.Metadata.UID)
		By("finding the cluster in the tenant list by its public UID")
		listed := expectSucceed(tenantAPI.listedResource(ctx, "/v1/clusters", created.Metadata.UID))
		Expect(listed.Metadata).To(Equal(created.Metadata))
		nvkeClusterObject := &unstructured.Unstructured{}
		nvkeClusterObject.SetGroupVersionKind(schema.GroupVersionKind{Group: "service.nvke.nvidia.com", Version: "v1", Kind: "NVKECluster"})
		Expect(managementClient.Get(ctx, client.ObjectKey{Namespace: cfg.ClusterService.TenantNamespace, Name: clusterName}, nvkeClusterObject)).To(Succeed())
		Expect(string(nvkeClusterObject.GetUID())).To(Equal(created.Metadata.UID))

		By("reading the cluster by public UID and waiting for its backing NVKE controller record")
		eventuallyCluster(ctx, provisionTimeout, func(g Gomega, view clusterView) {
			id, err := uuid.Parse(view.Status.ID)
			g.Expect(err).NotTo(HaveOccurred(), "backing cluster ID: %+v", view.Status.Conditions)
			controllerClusterID = id
		})
		AddReportEntry("NVKE controller cluster ID", controllerClusterID.String())
		controllerCluster = expectSucceed(nvkeController.WaitForClusterReady(ctx, controllerClusterID))
		Expect(controllerCluster.ID).To(Equal(controllerClusterID))
		controllerClusterName = controllerCluster.Name

		By("observing the selected class, releases and worker readiness through the tenant API")
		var workerPoolID uuid.UUID
		eventuallyCluster(ctx, provisionTimeout, func(g Gomega, view clusterView) {
			g.Expect(view.Metadata).To(Equal(created.Metadata))
			g.Expect(view.Spec.ControlPlaneClass).To(Equal(controlPlaneClass.Metadata.Name))
			g.Expect(view.Spec.Release.Channel.Name).To(Equal(releaseChannel.Metadata.Name))
			g.Expect(view.Status.ID).To(Equal(controllerClusterID.String()))
			g.Expect(view.Status.ObservedGeneration).To(Equal(nvkeClusterObject.GetGeneration()))
			g.Expect(view.Status.CurrentRelease.Name).To(Equal(clusterName + "-release"))
			g.Expect(view.Status.CurrentRelease.Version).To(Equal(defaultKubernetesVersion))
			g.Expect(view.Status.NodePools).To(HaveLen(1))
			pool := view.pool(g, workerPoolName)
			g.Expect(pool.CurrentRelease.Name).To(Equal(nodeProfile.Metadata.Name))
			g.Expect(pool.CurrentRelease.Version).To(Equal(nodeProfileSpec.Tag))
			g.Expect(pool.ReadyReplicas).To(Equal(1), "pool status: %+v", pool)
			g.Expect(pool.ID).NotTo(Equal(uuid.Nil))
			workerPoolID = pool.ID
			g.Expect(view.ready(g).ObservedGeneration).To(Equal(nvkeClusterObject.GetGeneration()))
		})

		By("verifying the backing cluster configuration and controller-reported node readiness")
		Expect(controllerCluster.ControlPlaneKubernetesVersion).To(Equal(defaultKubernetesVersion))
		controllerPools := expectSucceed(nvkeController.ListNodePools(ctx, controllerClusterID))
		Expect(controllerPools).To(HaveLen(1))
		Expect(controllerPools[0].ID).To(Equal(workerPoolID))
		worker := expectSucceed(nvkeController.WaitForReadyNodeInPool(ctx, workerPoolID))

		capiCluster := &unstructured.Unstructured{}
		capiCluster.SetGroupVersionKind(schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "Cluster"})
		Expect(managementClient.Get(ctx, client.ObjectKey{Namespace: mgmtns.Namespace(), Name: controllerClusterName}, capiCluster)).To(Succeed())
		infrastructureKind, found, err := unstructured.NestedString(capiCluster.Object, "spec", "infrastructureRef", "kind")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(infrastructureKind).To(Equal(capdInfrastructureKind))
		Eventually(func(ctx context.Context) error {
			return nvkeController.AssertControlPlaneNodesReady(ctx, controllerClusterID, 1)
		}).WithContext(ctx).WithTimeout(provisionTimeout).WithPolling(pollInterval).Should(Succeed())

		By("checking that both controller-reported nodes are Ready in the workload API")
		workloadClients = expectSucceed(kube.BuildTenantClientFactory(restConfig))
		waitForNodesReadyInWorkload(ctx, 2*time.Minute, worker.Name)

		By("observing the admin kubeconfig Secret before cluster deletion")
		Eventually(func(ctx context.Context) error {
			return tenantauth.AssertAdminKubeconfigPublished(ctx, managementClient, controllerClusterName)
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(pollInterval).Should(Succeed())
		clusterReady = true
	}, SpecTimeout(35*time.Minute))

	It("adds, scales, updates and removes a node pool", Label("node-pools"), func(ctx SpecContext) {
		if !clusterReady {
			Skip("the cluster did not become Ready")
		}
		setReplicas := func(count int) func(map[string]any) {
			return func(pool map[string]any) { pool["replicas"] = count }
		}

		By("adding pool " + extraPoolName + " through the tenant API")
		etagBeforeScaleUp, err := tenantAPI.update(ctx, clusterPath, pollInterval, func(spec map[string]any) error {
			pools, _ := spec["node_pools"].([]any)
			spec["node_pools"] = append(pools, map[string]any{
				"name":          extraPoolName,
				"instance_type": capdInstanceType,
				"replicas":      1,
				"node_profile":  nodeProfileSpec.Profile + ":" + nodeProfileSpec.Tag,
				// Without a budget the NVKE controller never marks an outdated worker.
				"rollout": map[string]any{"strategy": map[string]any{
					"type":       "RollingUpdate",
					"disruption": map[string]any{"budgets": []map[string]string{{"nodes": "1"}}},
				}},
			})
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		extraPoolID := waitForPoolReady(ctx, extraPoolName, nodeProfile.Metadata.Name, 1)
		originalWorker := waitForWorkersReady(ctx, extraPoolID, 1)[0]

		By("scaling pool " + extraPoolName + " up to 2")
		_, err = tenantAPI.update(ctx, clusterPath, pollInterval, editPool(extraPoolName, setReplicas(2)))
		Expect(err).NotTo(HaveOccurred())
		waitForPoolReady(ctx, extraPoolName, nodeProfile.Metadata.Name, 2)
		workersAfterScaleUp := waitForWorkersReady(ctx, extraPoolID, 2)
		surplusWorker := workersAfterScaleUp[slices.IndexFunc(workersAfterScaleUp, func(node api.Node) bool { return node.ID != originalWorker.ID })]

		By("rejecting a write that carries the ETag from before the scale-up")
		staleWriteBody, _, err := tenantAPI.replacement(ctx, clusterPath, editPool(extraPoolName, setReplicas(0)))
		Expect(err).NotTo(HaveOccurred())
		_, err = tenantAPI.request(ctx, http.MethodPut, clusterPath, staleWriteBody, etagBeforeScaleUp, http.StatusPreconditionFailed, nil)
		Expect(err).NotTo(HaveOccurred(), "a stale If-Match must return 412")
		var clusterAfterStaleWrite clusterView
		_, err = tenantAPI.request(ctx, http.MethodGet, clusterPath, nil, "", http.StatusOK, &clusterAfterStaleWrite)
		Expect(err).NotTo(HaveOccurred())
		Expect(clusterAfterStaleWrite.Spec.NodePools).To(ContainElement(And(HaveField("Name", extraPoolName), HaveField("Replicas", 2))))

		By("scaling pool " + extraPoolName + " down to 1")
		_, err = tenantAPI.update(ctx, clusterPath, pollInterval, editPool(extraPoolName, setReplicas(1)))
		Expect(err).NotTo(HaveOccurred())
		// Removing a node before the lower count arrives would start a replacement.
		Eventually(func(g Gomega, ctx context.Context) {
			pool, _, getErr := nvkeController.GetNodePool(ctx, extraPoolID)
			g.Expect(getErr).NotTo(HaveOccurred())
			g.Expect(pool).NotTo(BeNil())
			g.Expect(pool.DesiredNodeCount).To(Equal(1))
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(pollInterval).Should(Succeed())
		// The NVKE controller keeps a surplus worker until something asks for its removal.
		holdCtx, cancelHold := context.WithTimeout(ctx, 2*time.Minute)
		defer cancelHold()
		Expect(nvkeController.WaitForProvisionedNodeCountStable(holdCtx, extraPoolID, 2, 20*time.Second)).To(Succeed(), "both workers should stay until one is labeled")
		By("labeling surplus worker " + surplusWorker.Name + " with " + terminateLabel + " and checking that it is not replaced")
		labelForTermination(ctx, surplusWorker.Name, "e2e-scale-down")
		waitForPoolReady(ctx, extraPoolName, nodeProfile.Metadata.Name, 1)
		waitUntilGoneFromWorkload(ctx, surplusWorker.Name)
		Expect(nvkeController.WaitForProvisionedNodeCountStable(ctx, extraPoolID, 1, 30*time.Second)).To(Succeed())

		revisedProfile := capdNodeProfile(clusterName, clusterName+"-profile-r2", revisedProfileTag, "echo node-profile-r2")
		By("publishing node profile " + revisedProfile.name)
		publishedRevision, revisedProfilePath, err := operatorAPI.create(ctx, revisedProfile.collection, revisedProfile.name, revisedProfile.spec)
		if revisedProfilePath != "" {
			catalogPaths = append(catalogPaths, revisedProfilePath)
		}
		Expect(err).NotTo(HaveOccurred())

		By("moving pool " + extraPoolName + " to node profile " + revisedProfile.name)
		_, err = tenantAPI.update(ctx, clusterPath, pollInterval, editPool(extraPoolName, func(pool map[string]any) {
			pool["node_profile"] = clusterName + ":" + revisedProfileTag
		}))
		Expect(err).NotTo(HaveOccurred())
		waitForPoolReady(ctx, extraPoolName, publishedRevision.Metadata.Name, 1)
		Eventually(func(g Gomega, ctx context.Context) {
			node, getErr := nvkeController.GetNode(ctx, originalWorker.ID)
			g.Expect(getErr).NotTo(HaveOccurred())
			g.Expect(node.Conditions.MarkedForRecycling.Status).To(Equal(api.ConditionStatusTrue))
		}).WithContext(ctx).WithTimeout(5*time.Minute).WithPolling(pollInterval).Should(Succeed(), "the outdated worker should be marked for replacement")
		// The NVKE controller marks an outdated worker and leaves its removal to something else.
		By("labeling marked worker " + originalWorker.Name + " with " + terminateLabel + " and waiting for its replacement")
		labelForTermination(ctx, originalWorker.Name, "e2e-recycle")
		Expect(nvkeController.WaitForProvisionedNodeCountExcluding(ctx, extraPoolID, 1, originalWorker.ID)).To(Succeed())
		replacementWorker := waitForWorkersReady(ctx, extraPoolID, 1)[0]
		waitUntilGoneFromWorkload(ctx, originalWorker.Name)
		waitForPoolReady(ctx, extraPoolName, publishedRevision.Metadata.Name, 1)
		eventuallyCluster(ctx, provisionTimeout, func(g Gomega, view clusterView) {
			g.Expect(view.pool(g, extraPoolName).UpdatedReplicas).To(HaveValue(Equal(1)), "the replacement worker should match the new node profile")
		})

		By("deprecating node profile " + nodeProfile.Metadata.Name + " through the operator API")
		nodeProfilePath := "/v1/node-profiles/" + nodeProfile.Metadata.Name
		_, err = operatorAPI.update(ctx, nodeProfilePath, pollInterval, func(spec map[string]any) error {
			spec["lifecycle"] = map[string]any{"deprecated": true}
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func(g Gomega, ctx context.Context) {
			var stored struct {
				Spec struct {
					Lifecycle struct {
						Deprecated bool `json:"deprecated"`
					} `json:"lifecycle"`
				} `json:"spec"`
			}
			_, getErr := operatorAPI.request(ctx, http.MethodGet, nodeProfilePath, nil, "", http.StatusOK, &stored)
			g.Expect(getErr).NotTo(HaveOccurred())
			g.Expect(stored.Spec.Lifecycle.Deprecated).To(BeTrue(), "the operator API should report the profile deprecated")
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(pollInterval).Should(Succeed())

		By("scaling pool " + workerPoolName + ", which is pinned to the deprecated profile, up to 2")
		_, err = tenantAPI.update(ctx, clusterPath, pollInterval, editPool(workerPoolName, setReplicas(2)))
		Expect(err).NotTo(HaveOccurred())
		waitForWorkersReady(ctx, waitForPoolReady(ctx, workerPoolName, nodeProfile.Metadata.Name, 2), 2)

		By("removing pool " + extraPoolName)
		_, err = tenantAPI.update(ctx, clusterPath, pollInterval, editPool(extraPoolName, nil))
		Expect(err).NotTo(HaveOccurred())
		Expect(nvkeController.WaitForNodePoolDeleted(ctx, extraPoolID)).To(Succeed())
		waitUntilGoneFromWorkload(ctx, replacementWorker.Name)
		eventuallyCluster(ctx, removeTimeout, func(g Gomega, view clusterView) {
			g.Expect(view.Status.NodePools).To(HaveLen(1))
			view.pool(g, workerPoolName)
			view.ready(g)
		})
	}, SpecTimeout(20*time.Minute))

	It("deletes the cluster", Label("delete"), func(ctx SpecContext) {
		if clusterPath == "" {
			Skip("no cluster was created")
		}
		if anySpecFailed && cfg.Lifecycle.PreserveOnFailure {
			Skip("preserving the failed run")
		}
		deleteCluster(ctx)
	}, SpecTimeout(removeTimeout+2*time.Minute))

	AfterAll(func(ctx SpecContext) {
		if anySpecFailed && cfg.Lifecycle.PreserveOnFailure {
			GinkgoLogr.Info("preserving failed cluster-service run", "name", clusterName, "cluster", clusterPath, "catalog", catalogPaths)
			return
		}
		// Keep the catalog available while the cluster can still reconcile.
		if clusterPath != "" {
			deleteCluster(ctx)
		}
		By("removing the run's catalog through the operator API")
		var cleanupErr error
		for _, path := range slices.Backward(catalogPaths) {
			cleanupErr = errors.Join(cleanupErr, operatorAPI.deleteAndWait(ctx, path, pollInterval))
		}
		Expect(cleanupErr).NotTo(HaveOccurred())
	}, NodeTimeout(removeTimeout+2*time.Minute))
})

// A search for capd lists everything another backend would supply.
const (
	capdInstanceType       = "docker"
	capdInfrastructureKind = "DockerCluster"
)

type catalogResource struct {
	collection string
	name       string
	spec       map[string]any
}

// editPool returns a spec edit for the named pool. A nil edit removes the pool.
func editPool(name string, edit func(pool map[string]any)) func(spec map[string]any) error {
	return func(spec map[string]any) error {
		pools, _ := spec["node_pools"].([]any)
		index := slices.IndexFunc(pools, func(item any) bool {
			pool, _ := item.(map[string]any)
			return pool["name"] == name
		})
		if index < 0 {
			return fmt.Errorf("pool %q is not in the cluster spec", name)
		}
		if edit == nil {
			spec["node_pools"] = slices.Delete(pools, index, index+1)
			return nil
		}
		edit(pools[index].(map[string]any))
		return nil
	}
}

// capdMachineInit omits bootstrap_files. A stored empty list is left out of GET, and the immutable machine_init then rejects that body on PUT.
func capdMachineInit(extraCommands ...string) map[string]any {
	return map[string]any{
		"bootstrap": map[string]any{
			"pre_bootstrap_commands": append(nvke.ContainerCAPIReadyCommands(), extraCommands...),
		},
	}
}

// capdNodeProfile returns one revision of a profile. Extra commands make its workers differ from another revision's.
func capdNodeProfile(runName, resourceName, tag string, extraCommands ...string) catalogResource {
	return catalogResource{"/v1/node-profiles", resourceName, map[string]any{
		"profile":           runName,
		"tag":               tag,
		"machine_image_ref": map[string]string{"name": runName + "-image"},
		"machine_init":      capdMachineInit(extraCommands...),
	}}
}

// capdCatalog lists the public operator API requests in dependency order.
func capdCatalog(runName string) []catalogResource {
	return []catalogResource{
		{"/v1/machine-images", runName + "-image", map[string]any{
			"operating_system": map[string]string{"family": "ubuntu", "version": "24.04"},
			"architecture":     runtime.GOARCH,
			"build_date":       "2026-01-01",
			"nico":             map[string]string{"ipxe_script": "#!ipxe\necho CAPD boots the runner-selected Docker image\nexit 1\n"},
		}},
		{"/v1/cluster-releases", runName + "-release", map[string]any{
			"kubernetes":        map[string]string{"version": defaultKubernetesVersion},
			"machine_image_ref": map[string]string{"name": runName + "-image"},
			"machine_init":      capdMachineInit(),
		}},
		capdNodeProfile(runName, runName+"-profile", defaultKubernetesVersion),
		{"/v1/control-plane-classes", runName + "-class", map[string]any{
			"control_plane": map[string]any{
				"replicas":                  1,
				"instance_type_preferences": []string{capdInstanceType},
				"system_reserved_memory":    "1Gi",
			},
			"rollout": map[string]any{
				"strategy": map[string]any{
					"type":           "RollingUpdate",
					"rolling_update": map[string]int{"max_surge": 1},
				},
			},
		}},
		{"/v1/cluster-release-channels", runName + "-channel", map[string]any{
			"releases": map[string][]map[string]string{
				defaultKubernetesVersion: {
					{"name": runName + "-release", "minimum_upgrade_age": "0s"},
				},
			},
		}},
	}
}
