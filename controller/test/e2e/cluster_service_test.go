// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"runtime"
	"slices"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/authtoken"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/kube"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/mgmtns"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/nvke"
	"github.com/dsx-ai-factory/nvke/controller/test/e2e/internal/tenantauth"
)

type serviceCondition struct {
	Type, Status, Reason, Message string
	ObservedGeneration            int64 `json:"observed_generation"`
}

// Only the public fields observed by this journey. In particular, metadata.uid
// identifies the service object and status.id identifies the backing controller cluster.
type clusterView struct {
	serviceIdentity
	Spec struct {
		ControlPlaneClass string `json:"control_plane_class"`
		Release           struct {
			Channel struct{ Name string } `json:"channel"`
		} `json:"release"`
	} `json:"spec"`
	Status struct {
		ID                 string                         `json:"id"`
		ObservedGeneration int64                          `json:"observed_generation"`
		CurrentRelease     struct{ Name, Version string } `json:"current_release"`
		Conditions         []serviceCondition             `json:"conditions"`
	} `json:"status"`
}

var _ = Describe("Cluster Service on CAPD", Ordered, ContinueOnFailure, Serial, Label("cluster-service"), func() {
	var (
		operatorAPI, tenantAPI   clusterServiceClient
		controller               *nvke.Client
		managementClient         client.Client
		restConfig               *rest.Config
		cfg                      config.Config
		clusterName, clusterPath string
		controllerClusterName    string
		controllerClusterID      uuid.UUID
		catalogPaths             []string
		published                map[string]serviceIdentity
		failed                   bool
	)
	const (
		provision = 15 * time.Minute
		remove    = 10 * time.Minute
		poll      = 2 * time.Second
	)

	BeforeAll(func(ctx SpecContext) {
		cfg = expectSucceed(config.Load(cfgPath))
		Expect(cfg.Lifecycle.SkipDelete).To(BeFalse(), "cluster-service requires cleanup")
		Expect(cfg.Lifecycle.ReuseCluster).To(BeEmpty(), "cluster-service requires a new cluster")
		restConfig = expectSucceed(kube.RESTConfig(cfg.Kube.Kubeconfig, cfg.Kube.Context))
		clientset := expectSucceed(kubernetes.NewForConfig(restConfig))
		forward := func(surface, audience string) clusterServiceClient {
			f := expectSucceed(kube.SharedServiceForwarder(restConfig, cfg.ClusterService.Namespace, "cluster-service-"+surface+"-api", "http"))
			tokens := expectSucceed(authtoken.New(clientset, authtoken.Options{
				Namespace: cfg.ClusterService.Namespace, ServiceAccount: "cluster-service-e2e-" + surface, Audience: audience,
			}))
			return clusterServiceClient{baseURL: f.BaseURL(), client: f.HTTPClient(), tokens: tokens}
		}
		operatorAPI = forward("operator", "operator.nvke.nvidia.com")
		tenantAPI = forward("tenant", "nvke.nvidia.com")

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
		published = make(map[string]serviceIdentity)
		for _, resource := range capdCatalog(clusterName) {
			created, path, err := operatorAPI.create(ctx, resource.collection, resource.name, resource.spec)
			if path != "" {
				catalogPaths = append(catalogPaths, path)
			}
			Expect(err).NotTo(HaveOccurred())
			published[resource.collection] = created
		}
	}, NodeTimeout(time.Minute))

	AfterEach(func(ctx SpecContext) {
		if CurrentSpecReport().Failed() {
			failed = true
			if controllerClusterID != uuid.Nil {
				AddReportEntry("NVKE controller node diagnostics", string(controller.CollectNodeDiagnostics(ctx, controllerClusterID)))
			}
		}
	}, NodeTimeout(time.Minute))

	It("discovers the published control-plane offering", Label("catalog-discovery"), func(ctx SpecContext) {
		readOffering := func(collection string, spec any) {
			GinkgoHelper()
			want := published[collection]
			listed := expectSucceed(tenantAPI.listedResource(ctx, collection, want.Metadata.UID))
			Expect(listed.Metadata).To(Equal(want.Metadata))
			var detail serviceItem
			_, err := tenantAPI.get(ctx, collection+"/"+listed.Metadata.Name, &detail)
			Expect(err).NotTo(HaveOccurred())
			Expect(detail.Metadata).To(Equal(listed.Metadata))
			Expect(string(detail.Spec)).To(MatchJSON(string(listed.Spec)))
			Expect(json.Unmarshal(listed.Spec, spec)).To(Succeed())
		}
		var class struct {
			ControlPlane struct{ Replicas int } `json:"control_plane"`
		}
		readOffering("/v1/control-plane-classes", &class)
		Expect(class.ControlPlane.Replicas).To(Equal(1))
		var channel struct {
			DefaultVersion string `json:"default_version"`
		}
		readOffering("/v1/cluster-release-channels", &channel)
		Expect(channel.DefaultVersion).To(Equal(defaultKubernetesVersion))
	}, SpecTimeout(time.Minute))

	It("creates, lists and views a cluster with a Ready control-plane node", Label("create-and-view"), func(ctx SpecContext) {
		By("verifying the NVKE controller requires authentication")
		status, _, _ := authnListClusters(ctx, authnClient(restConfig, nil))
		Expect(status).To(Equal(http.StatusUnauthorized), "anonymous GET /api/clusters")

		managementClient = expectSucceed(kube.RuntimeClient(restConfig))
		controller = expectSucceed(nvke.NewClient(ctx, restConfig, nvke.Options{Provision: provision, Delete: remove, Poll: poll}))

		By("creating tenant cluster " + clusterName)
		created, path, createErr := tenantAPI.create(ctx, "/v1/clusters", clusterName, map[string]any{
			"cluster_network": map[string]any{
				"pods":     map[string][]string{"cidr_blocks": {"10.244.0.0/16"}},
				"services": map[string][]string{"cidr_blocks": {"10.96.0.0/12"}},
			},
			"release":             map[string]any{"channel": map[string]string{"name": clusterName + "-channel"}},
			"control_plane_class": clusterName + "-class",
		})
		clusterPath = path
		Expect(createErr).NotTo(HaveOccurred())
		AddReportEntry("Tenant cluster UID", created.Metadata.UID)
		By("finding the cluster in the tenant list by its public UID")
		listed := expectSucceed(tenantAPI.listedResource(ctx, "/v1/clusters", created.Metadata.UID))
		Expect(listed.Metadata).To(Equal(created.Metadata))
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "service.nvke.nvidia.com", Version: "v1", Kind: "NVKECluster"})
		Expect(managementClient.Get(ctx, client.ObjectKey{Namespace: cfg.ClusterService.TenantNamespace, Name: clusterName}, obj)).To(Succeed())
		Expect(string(obj.GetUID())).To(Equal(created.Metadata.UID))

		By("reading the cluster by public UID and waiting for its backing NVKE controller record")
		Eventually(func(g Gomega, ctx context.Context) {
			var view clusterView
			_, err := tenantAPI.get(ctx, clusterPath, &view)
			g.Expect(err).NotTo(HaveOccurred())
			id, err := uuid.Parse(view.Status.ID)
			g.Expect(err).NotTo(HaveOccurred(), "backing cluster ID: %+v", view.Status.Conditions)
			controllerClusterID = id
		}).WithContext(ctx).WithTimeout(provision).WithPolling(poll).Should(Succeed())
		AddReportEntry("NVKE controller cluster ID", controllerClusterID.String())
		controllerCluster := expectSucceed(controller.WaitForClusterReady(ctx, controllerClusterID))
		Expect(controllerCluster.ID).To(Equal(controllerClusterID))
		controllerClusterName = controllerCluster.Name

		By("observing the selected class, release and Ready condition for this generation")
		Eventually(func(g Gomega, ctx context.Context) {
			var view clusterView
			_, err := tenantAPI.get(ctx, clusterPath, &view)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(view.Metadata).To(Equal(created.Metadata))
			g.Expect(view.Spec.ControlPlaneClass).To(Equal(clusterName + "-class"))
			g.Expect(view.Spec.Release.Channel.Name).To(Equal(clusterName + "-channel"))
			g.Expect(view.Status.ID).To(Equal(controllerClusterID.String()))
			g.Expect(view.Status.ObservedGeneration).To(Equal(obj.GetGeneration()))
			g.Expect(view.Status.CurrentRelease.Name).To(Equal(clusterName + "-release"))
			g.Expect(view.Status.CurrentRelease.Version).To(Equal(defaultKubernetesVersion))
			index := slices.IndexFunc(view.Status.Conditions, func(c serviceCondition) bool { return c.Type == "Ready" })
			g.Expect(index).To(BeNumerically(">=", 0), "Ready condition missing: %+v", view.Status.Conditions)
			ready := view.Status.Conditions[index]
			g.Expect(ready.Status).To(Equal("True"), "%s: %s", ready.Reason, ready.Message)
			g.Expect(ready.ObservedGeneration).To(Equal(obj.GetGeneration()))
		}).WithContext(ctx).WithTimeout(provision).WithPolling(poll).Should(Succeed())

		By("verifying the backing cluster configuration and controller-reported node readiness")
		Expect(controllerCluster.ControlPlaneKubernetesVersion).To(Equal(defaultKubernetesVersion))
		Expect(expectSucceed(controller.ListNodePools(ctx, controllerClusterID))).To(BeEmpty(), "control plane only")

		capiCluster := &unstructured.Unstructured{}
		capiCluster.SetGroupVersionKind(schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "Cluster"})
		Expect(managementClient.Get(ctx, client.ObjectKey{Namespace: mgmtns.Namespace(), Name: controllerClusterName}, capiCluster)).To(Succeed())
		kind, found, err := unstructured.NestedString(capiCluster.Object, "spec", "infrastructureRef", "kind")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(kind).To(Equal("DockerCluster"))
		Eventually(func(ctx context.Context) error {
			return controller.AssertControlPlaneNodesReady(ctx, controllerClusterID, 1)
		}).WithContext(ctx).WithTimeout(provision).WithPolling(poll).Should(Succeed())

		By("checking that the controller-reported control-plane node is Ready in the workload API")
		workloadClients := expectSucceed(kube.BuildTenantClientFactory(restConfig))
		assertControlPlaneNodesReadyInTenant(ctx, workloadClients, controller, controllerCluster, 1, 2*time.Minute)

		By("observing the admin kubeconfig Secret before cluster deletion")
		Eventually(func(ctx context.Context) error {
			return tenantauth.AssertAdminKubeconfigPublished(ctx, managementClient, controllerClusterName)
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(poll).Should(Succeed())
	}, SpecTimeout(35*time.Minute))

	AfterAll(func(ctx SpecContext) {
		if failed && cfg.Lifecycle.PreserveOnFailure {
			GinkgoLogr.Info("preserving failed cluster-service run", "name", clusterName, "cluster", clusterPath, "catalog", catalogPaths)
			return
		}
		if clusterPath != "" {
			// Keep the catalog available while the cluster can still reconcile.
			By("deleting tenant cluster " + clusterName + " and waiting for it to disappear")
			Expect(tenantAPI.deleteAndWait(ctx, clusterPath, poll)).To(Succeed())
		}
		By("removing the run's catalog through the operator API")
		var cleanupErr error
		for _, path := range slices.Backward(catalogPaths) {
			cleanupErr = errors.Join(cleanupErr, operatorAPI.deleteAndWait(ctx, path, poll))
		}
		Expect(cleanupErr).NotTo(HaveOccurred())
		if controllerClusterID != uuid.Nil {
			Expect(controller.WaitForClusterDeleted(ctx, controllerClusterID)).To(Succeed())
		}
		if controllerClusterName != "" {
			By("verifying the admin kubeconfig Secret disappeared")
			Eventually(func(ctx context.Context) error {
				return tenantauth.AssertAdminKubeconfigDeleted(ctx, managementClient, controllerClusterName)
			}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(poll).Should(Succeed())
		}
	}, NodeTimeout(remove+2*time.Minute))
})

type catalogResource struct {
	collection string
	name       string
	spec       map[string]any
}

// capdCatalog lists the public operator API requests in dependency order.
func capdCatalog(name string) []catalogResource {
	return []catalogResource{
		{"/v1/machine-images", name + "-image", map[string]any{
			"operating_system": map[string]string{"family": "ubuntu", "version": "24.04"},
			"architecture":     runtime.GOARCH,
			"build_date":       "2026-01-01",
			"nico":             map[string]string{"ipxe_script": "#!ipxe\necho CAPD boots the runner-selected Docker image\nexit 1\n"},
		}},
		{"/v1/cluster-releases", name + "-release", map[string]any{
			"kubernetes":        map[string]string{"version": defaultKubernetesVersion},
			"machine_image_ref": map[string]string{"name": name + "-image"},
			"machine_init": map[string]any{
				"bootstrap": map[string]any{
					"bootstrap_files":        []any{},
					"pre_bootstrap_commands": nvke.ContainerCAPIReadyCommands(),
				},
			},
		}},
		{"/v1/control-plane-classes", name + "-class", map[string]any{
			"control_plane": map[string]any{
				"replicas":                  1,
				"instance_type_preferences": []string{"docker"},
				"system_reserved_memory":    "1Gi",
			},
			"rollout": map[string]any{
				"strategy": map[string]any{
					"type":           "RollingUpdate",
					"rolling_update": map[string]int{"max_surge": 1},
				},
			},
		}},
		{"/v1/cluster-release-channels", name + "-channel", map[string]any{
			"releases": map[string][]map[string]string{
				defaultKubernetesVersion: {
					{"name": name + "-release", "minimum_upgrade_age": "0s"},
				},
			},
		}},
	}
}
