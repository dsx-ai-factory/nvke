// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package e2e

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"time"

	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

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

var _ = Describe("Cluster Service on CAPD", Ordered, Serial, Label("cluster-service"), func() {
	var (
		operator, tenant         serviceAPI
		controller               *nvke.Client
		management               client.Client
		workloads                *kube.TenantClientFactory
		cfg                      config.Config
		clusterName, vip         string
		clusterPath, backingName string
		backingID                uuid.UUID
		catalogPaths             []string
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
		restConfig := expectSucceed(kube.RESTConfig(cfg.Kube.Kubeconfig, cfg.Kube.Context))
		management = expectSucceed(kube.RuntimeClient(restConfig))
		controller = expectSucceed(nvke.NewClient(ctx, restConfig, nvke.Options{Provision: provision, Delete: remove, Poll: poll}))
		workloads = expectSucceed(kube.BuildTenantClientFactory(restConfig))
		forward := func(name string) serviceAPI {
			f := expectSucceed(kube.SharedServiceForwarder(restConfig, cfg.ClusterService.Namespace, name, "http"))
			return serviceAPI{baseURL: f.BaseURL(), client: f.HTTPClient()}
		}
		operator = forward("management-engine-operator-api")
		tenant = forward("management-engine-tenant-api")
		clusterName = "e2e-svc-" + uuid.NewString()[:8]
		vip = expectSucceed(availableControlPlaneVIP(ctx, controller, capdControlPlaneVIP))
	}, NodeTimeout(time.Minute))

	AfterEach(func(ctx SpecContext) {
		if CurrentSpecReport().Failed() {
			failed = true
			if backingID != uuid.Nil {
				AddReportEntry("NVKE controller node diagnostics", string(controller.CollectNodeDiagnostics(ctx, backingID)))
			}
		}
	}, NodeTimeout(time.Minute))

	It("publishes and discovers the control-plane offering", func(ctx SpecContext) {
		publish := func(collection, name string, spec map[string]any) {
			GinkgoHelper()
			_, path, err := operator.create(ctx, collection, name, spec)
			if path != "" {
				catalogPaths = append(catalogPaths, path)
			}
			Expect(err).NotTo(HaveOccurred())
		}
		publish("/v1/machine-images", clusterName+"-image", map[string]any{
			"operating_system": map[string]string{"family": "ubuntu", "version": "24.04"},
			"architecture":     runtime.GOARCH,
			"build_date":       "2026-01-01",
			"nico":             map[string]string{"ipxe_script": "#!ipxe\necho CAPD boots the runner-selected Docker image\nexit 1\n"},
		})
		publish("/v1/cluster-releases", clusterName+"-release", map[string]any{
			"kubernetes":        map[string]string{"version": defaultKubernetesVersion},
			"machine_image_ref": map[string]string{"name": clusterName + "-image"},
			"machine_init": map[string]any{
				"bootstrap": map[string]any{
					"bootstrap_files":        []any{},
					"pre_bootstrap_commands": nvke.ContainerCAPIReadyCommands(),
				},
			},
		})
		publish("/v1/control-plane-classes", clusterName+"-class", map[string]any{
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
		})
		publish("/v1/cluster-release-channels", clusterName+"-channel", map[string]any{
			"releases": map[string][]map[string]string{
				defaultKubernetesVersion: {
					{"name": clusterName + "-release", "minimum_upgrade_age": "0s"},
				},
			},
		})

		var class struct {
			Spec struct {
				ControlPlane struct{ Replicas int } `json:"control_plane"`
			} `json:"spec"`
		}
		_, err := tenant.get(ctx, "/v1/control-plane-classes/"+clusterName+"-class", &class)
		Expect(err).NotTo(HaveOccurred())
		Expect(class.Spec.ControlPlane.Replicas).To(Equal(1))
		var channel struct {
			Spec struct {
				DefaultVersion string `json:"default_version"`
			} `json:"spec"`
		}
		_, err = tenant.get(ctx, "/v1/cluster-release-channels/"+clusterName+"-channel", &channel)
		Expect(err).NotTo(HaveOccurred())
		Expect(channel.Spec.DefaultVersion).To(Equal(defaultKubernetesVersion))
	}, SpecTimeout(time.Minute))

	It("creates, lists and views a cluster with a Ready control-plane node", func(ctx SpecContext) {
		By("creating tenant cluster " + clusterName + " and finding its public UID in the list")
		created, path, createErr := tenant.create(ctx, "/v1/clusters", clusterName, map[string]any{
			"cluster_network": map[string]any{
				"pods":     map[string][]string{"cidr_blocks": {"10.244.0.0/16"}},
				"services": map[string][]string{"cidr_blocks": {"10.96.0.0/12"}},
			},
			"release":             map[string]any{"channel": map[string]string{"name": clusterName + "-channel"}},
			"control_plane_class": clusterName + "-class",
			"api_server_endpoint": map[string]string{"address": vip},
		})
		clusterPath = path
		Expect(createErr).NotTo(HaveOccurred())
		AddReportEntry("Tenant cluster UID", created.Metadata.UID)
		listed := expectSucceed(tenant.listedCluster(ctx, created.Metadata.UID))
		Expect(listed.Metadata).To(Equal(created.Metadata))
		obj := &unstructured.Unstructured{}
		obj.SetGroupVersionKind(schema.GroupVersionKind{Group: "service.nvke.nvidia.com", Version: "v1", Kind: "NVKECluster"})
		Expect(management.Get(ctx, client.ObjectKey{Namespace: cfg.ClusterService.TenantNamespace, Name: clusterName}, obj)).To(Succeed())
		Expect(string(obj.GetUID())).To(Equal(created.Metadata.UID))

		By("waiting for the cluster's backing controller record to be provisioned")
		Eventually(func(g Gomega, ctx context.Context) {
			var view clusterView
			_, err := tenant.get(ctx, clusterPath, &view)
			g.Expect(err).NotTo(HaveOccurred())
			id, err := uuid.Parse(view.Status.ID)
			g.Expect(err).NotTo(HaveOccurred(), "backing cluster ID: %+v", view.Status.Conditions)
			backingID = id
		}).WithContext(ctx).WithTimeout(provision).WithPolling(poll).Should(Succeed())
		AddReportEntry("NVKE controller cluster ID", backingID.String())
		backing := expectSucceed(controller.WaitForClusterReady(ctx, backingID))
		backingName = backing.Name

		By("observing the selected class, release and Ready condition for this generation")
		Eventually(func(g Gomega, ctx context.Context) {
			var view clusterView
			_, err := tenant.get(ctx, clusterPath, &view)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(view.Metadata).To(Equal(created.Metadata))
			g.Expect(view.Spec.ControlPlaneClass).To(Equal(clusterName + "-class"))
			g.Expect(view.Spec.Release.Channel.Name).To(Equal(clusterName + "-channel"))
			g.Expect(view.Status.ID).To(Equal(backingID.String()))
			g.Expect(view.Status.ObservedGeneration).To(Equal(obj.GetGeneration()))
			g.Expect(view.Status.CurrentRelease.Name).To(Equal(clusterName + "-release"))
			g.Expect(view.Status.CurrentRelease.Version).To(Equal(defaultKubernetesVersion))
			index := slices.IndexFunc(view.Status.Conditions, func(c serviceCondition) bool { return c.Type == "Ready" })
			g.Expect(index).To(BeNumerically(">=", 0), "Ready condition missing: %+v", view.Status.Conditions)
			ready := view.Status.Conditions[index]
			g.Expect(ready.Status).To(Equal("True"), "%s: %s", ready.Reason, ready.Message)
			g.Expect(ready.ObservedGeneration).To(Equal(obj.GetGeneration()))
		}).WithContext(ctx).WithTimeout(provision).WithPolling(poll).Should(Succeed())

		By("verifying the controller's control-plane node through Kubernetes")
		Expect(backing.ControlPlaneKubernetesVersion).To(Equal(defaultKubernetesVersion))
		Expect(backing.ControlPlaneVIP).To(HaveValue(Equal(vip)))
		Expect(expectSucceed(controller.ListNodePools(ctx, backingID))).To(BeEmpty(), "control plane only")

		capiCluster := &unstructured.Unstructured{}
		capiCluster.SetGroupVersionKind(schema.GroupVersionKind{Group: "cluster.x-k8s.io", Version: "v1beta2", Kind: "Cluster"})
		Expect(management.Get(ctx, client.ObjectKey{Namespace: mgmtns.Namespace(), Name: backingName}, capiCluster)).To(Succeed())
		kind, found, err := unstructured.NestedString(capiCluster.Object, "spec", "infrastructureRef", "kind")
		Expect(err).NotTo(HaveOccurred())
		Expect(found).To(BeTrue())
		Expect(kind).To(Equal("DockerCluster"))
		Eventually(func(ctx context.Context) error {
			return controller.AssertControlPlaneNodesReady(ctx, backingID, 1)
		}).WithContext(ctx).WithTimeout(provision).WithPolling(poll).Should(Succeed())
		Eventually(func(ctx context.Context) error {
			workload, err := workloads.GetAdminClient(ctx, backingName)
			if err != nil {
				return err
			}
			return controlPlaneNodesReadyInTenant(ctx, controller, backingID, workload, 1)
		}).WithContext(ctx).WithTimeout(2 * time.Minute).WithPolling(poll).Should(Succeed())
	}, SpecTimeout(35*time.Minute))

	AfterAll(func(ctx SpecContext) {
		if failed && cfg.Lifecycle.PreserveOnFailure {
			GinkgoLogr.Info("preserving failed cluster-service run", "name", clusterName, "cluster", clusterPath, "catalog", catalogPaths)
			return
		}
		if clusterPath != "" {
			// Keep the catalog available while the cluster can still reconcile.
			By("deleting tenant cluster " + clusterName + " and waiting for it to disappear")
			Expect(tenant.deleteAndWait(ctx, clusterPath)).To(Succeed())
		}
		var cleanupErr error
		for _, path := range slices.Backward(catalogPaths) {
			cleanupErr = errors.Join(cleanupErr, operator.deleteAndWait(ctx, path))
		}
		Expect(cleanupErr).NotTo(HaveOccurred())
		if backingID != uuid.Nil {
			Expect(controller.WaitForClusterDeleted(ctx, backingID)).To(Succeed())
		}
		if backingName != "" {
			Eventually(func(ctx context.Context) error {
				return tenantauth.AssertAdminKubeconfigDeleted(ctx, management, backingName)
			}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(poll).Should(Succeed())
		}
	}, NodeTimeout(remove+2*time.Minute))
})
