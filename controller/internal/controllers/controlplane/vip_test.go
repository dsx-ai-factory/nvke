// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controlplane_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/dsx-ai-factory/nvke/controller/internal/config"
	"github.com/dsx-ai-factory/nvke/controller/internal/constants"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/controllertest"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/controlplane"
	"github.com/dsx-ai-factory/nvke/controller/internal/controllers/dbreconcile/dbwrapper"
	"github.com/dsx-ai-factory/nvke/controller/internal/db"
	"github.com/dsx-ai-factory/nvke/controller/internal/testutil"
)

const (
	// The infrastructure cluster is a made-up kind: the controller follows the
	// CAPI Cluster's infrastructureRef and must not depend on a provider's types.
	infraClusterGroup   = "infrastructure.cluster.x-k8s.io"
	infraClusterVersion = "v1beta1"
	infraClusterKind    = "FakeInfraCluster"

	settleTime = 500 * time.Millisecond
)

func TestControlPlaneVIP(t *testing.T) {
	t.Parallel()
	env := startControlPlaneController(t)

	tests := []struct {
		name string
		// infraCluster is the infrastructure cluster as it is when CAPI reports the
		// infrastructure provisioned. Nil means it does not exist yet.
		infraCluster *unstructured.Unstructured
	}{
		{name: "the infrastructure cluster publishes no address at first", infraCluster: infraClusterWithVIP("")},
		{name: "the infrastructure cluster publishes something that is not an IP address at first", infraCluster: infraClusterWithVIP("vip.example.com")},
		{name: "the infrastructure cluster publishes an IPv6 address at first", infraCluster: infraClusterWithVIP("fd00::5")},
		{name: "the infrastructure cluster does not exist at first"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cluster := env.createCluster(t, &db.LoadBalancer{KubeVIP: &db.KubeVIPLoadBalancer{
				VIPFrom: &db.KubeVIPSource{InfraCluster: &db.InfraClusterVIPSource{}},
			}})
			if tt.infraCluster != nil {
				env.createOrUpdateInfraCluster(t, cluster.Name, tt.infraCluster)
			}

			env.createCAPICluster(t, cluster.Name)
			env.requireNever(t, cluster.ID, func(stored db.Cluster, nodes []db.Node) bool {
				return stored.ControlPlaneConfig.LoadBalancer.KubeVIP.VIP != "" || len(nodes) > 0
			}, "the VIP is read, and a control-plane node created, only once the infrastructure is provisioned")

			env.markInfrastructureProvisioned(t, cluster.Name)
			env.requireNever(t, cluster.ID, func(stored db.Cluster, nodes []db.Node) bool {
				return stored.ControlPlaneConfig.LoadBalancer.KubeVIP.VIP != "" || len(nodes) > 0
			}, "no VIP is stored and no control-plane node is created without a usable address")

			// Only the infrastructure cluster changes. The controller has to come back
			// to the cluster on its own.
			env.createOrUpdateInfraCluster(t, cluster.Name, infraClusterWithVIP("10.0.0.5"))
			env.requireEventually(t, cluster.ID, func(t require.TestingT, stored db.Cluster, nodes []db.Node) {
				assert.Equal(t, "10.0.0.5", stored.ControlPlaneConfig.LoadBalancer.KubeVIP.VIP)
				assert.Len(t, nodes, 1, "the control-plane node is created once the VIP is known")
			})

			// The address is resolved once. A later change on the infrastructure cluster
			// does not move a control plane that is already using it.
			resolved := env.cluster(t, cluster.ID)
			env.createOrUpdateInfraCluster(t, cluster.Name, infraClusterWithVIP("10.0.0.99"))
			env.touchCluster(t, cluster.ID)
			env.requireNever(t, cluster.ID, func(stored db.Cluster, _ []db.Node) bool {
				return stored.ControlPlaneConfig.LoadBalancer.KubeVIP.VIP != "10.0.0.5" ||
					stored.ControlPlaneConfig.ConfigurationID != resolved.ControlPlaneConfig.ConfigurationID
			}, "a resolved VIP is not resolved again")
		})
	}
}

// controlPlaneTestEnv is a running control-plane controller with the Kubernetes API
// and the database it works against.
type controlPlaneTestEnv struct {
	kube     client.Client
	database db.DB
}

func startControlPlaneController(t *testing.T) controlPlaneTestEnv {
	t.Helper()

	scheme := runtime.NewScheme()
	require.NoError(t, clusterv1.AddToScheme(scheme))
	require.NoError(t, apiextensionsv1.AddToScheme(scheme))

	logger := slog.New(slog.DiscardHandler)
	database := dbwrapper.New(testutil.WithoutRowLocks(db.NewDB(testutil.SetupDB(t.Context(), t,
		(*db.Cluster)(nil),
		(*db.ControlPlaneConfiguration)(nil),
		(*db.NodePool)(nil),
		(*db.NodeSet)(nil),
		(*db.Node)(nil),
	))), logger)

	mgr, err := controllertest.NewManager(scheme)
	require.NoError(t, err)
	controller := controlplane.NewController(config.Config{}, logger, database, nil, mgr.GetClient(), mgr.GetClient(), nil)
	require.NoError(t, controller.SetupWithManager(mgr))
	controllertest.Start(t.Context(), t, mgr)

	// Install CRD for fake infra cluster
	require.NoError(t, mgr.GetClient().Create(t.Context(), &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "fakeinfraclusters." + infraClusterGroup,
			Labels: map[string]string{clusterv1.GroupVersion.String(): infraClusterVersion},
		},
	}))
	return controlPlaneTestEnv{kube: mgr.GetClient(), database: database}
}

func (e controlPlaneTestEnv) createCluster(t *testing.T, loadBalancer *db.LoadBalancer) db.Cluster {
	t.Helper()

	spec := db.ControlPlaneConfigSpec{KubernetesVersion: "1.34.2", LoadBalancer: loadBalancer}
	cluster := db.Cluster{
		ID:                uuid.New(),
		Name:              "cluster-" + uuid.NewString()[:8],
		KubernetesVersion: spec.KubernetesVersion,
		PodCIDR:           "10.244.0.0/16",
		ServiceCIDR:       "10.96.0.0/12",
		ControlPlaneConfig: db.ControlPlaneConfig{
			ConfigurationID:        uuid.New(),
			DesiredCount:           1,
			ControlPlaneConfigSpec: spec,
		},
	}
	// The reconciler resolves the cluster's provider before anything else.
	cluster.SetNicoProvider(db.NicoClusterProvider{OrgID: "example-org", SiteID: uuid.New(), VpcID: uuid.New()})
	_, err := e.database.CreateControlPlaneConfiguration(t.Context(), &db.ControlPlaneConfiguration{
		ID:        cluster.ControlPlaneConfig.ConfigurationID,
		ClusterID: cluster.ID,
		Config:    spec,
	})
	require.NoError(t, err)
	_, err = e.database.CreateCluster(t.Context(), &cluster)
	require.NoError(t, err)
	return cluster
}

func (e controlPlaneTestEnv) createCAPICluster(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, e.kube.Create(t.Context(), &clusterv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: constants.LegacyManagementNamespace},
		Spec: clusterv1.ClusterSpec{
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{APIGroup: infraClusterGroup, Kind: infraClusterKind, Name: name},
		},
	}))
}

// markInfrastructureProvisioned does what CAPI does once the infrastructure
// cluster reports itself ready.
func (e controlPlaneTestEnv) markInfrastructureProvisioned(t *testing.T, name string) {
	t.Helper()
	capiCluster := e.capiCluster(t, name)
	capiCluster.Status.Initialization.InfrastructureProvisioned = ptr.To(true)
	capiCluster.Status.FailureDomains = []clusterv1.FailureDomain{{Name: "fd-a", ControlPlane: ptr.To(true)}}
	require.NoError(t, e.kube.Update(t.Context(), capiCluster))
}

// touchCluster writes the cluster's row back unchanged, so the controller
// reconciles the cluster again.
func (e controlPlaneTestEnv) touchCluster(t *testing.T, id uuid.UUID) {
	t.Helper()
	cluster := e.cluster(t, id)
	_, err := e.database.UpdateCluster(t.Context(), &cluster)
	require.NoError(t, err)
}

func (e controlPlaneTestEnv) capiCluster(t *testing.T, name string) *clusterv1.Cluster {
	t.Helper()
	capiCluster := &clusterv1.Cluster{}
	require.NoError(t, e.kube.Get(t.Context(), client.ObjectKey{Namespace: constants.LegacyManagementNamespace, Name: name}, capiCluster))
	return capiCluster
}

// infraClusterWithVIP is an infrastructure cluster that publishes vip in
// status.vip.address, or no address when vip is empty.
func infraClusterWithVIP(vip string) *unstructured.Unstructured {
	infraCluster := &unstructured.Unstructured{Object: map[string]any{}}
	if vip != "" {
		infraCluster.Object["status"] = map[string]any{"vip": map[string]any{"address": vip}}
	}
	return infraCluster
}

// createOrUpdateInfraCluster makes the infrastructure cluster that the CAPI
// Cluster called name refers to publish what infraCluster publishes.
func (e controlPlaneTestEnv) createOrUpdateInfraCluster(t *testing.T, name string, infraCluster *unstructured.Unstructured) {
	t.Helper()
	stored := &unstructured.Unstructured{}
	stored.SetAPIVersion(infraClusterGroup + "/" + infraClusterVersion)
	stored.SetKind(infraClusterKind)
	stored.SetNamespace(constants.LegacyManagementNamespace)
	stored.SetName(name)
	_, err := controllerutil.CreateOrUpdate(t.Context(), e.kube, stored, func() error {
		stored.Object["status"] = infraCluster.DeepCopy().Object["status"]
		return nil
	})
	require.NoError(t, err)
}

func (e controlPlaneTestEnv) cluster(t *testing.T, id uuid.UUID) db.Cluster {
	t.Helper()
	cluster, err := e.database.GetCluster(t.Context(), id)
	require.NoError(t, err)
	return cluster
}

// requireEventually waits until the cluster's records satisfy check.
func (e controlPlaneTestEnv) requireEventually(t *testing.T, id uuid.UUID, check func(require.TestingT, db.Cluster, []db.Node)) {
	t.Helper()
	require.EventuallyWithT(t, func(collect *assert.CollectT) { e.check(t.Context(), collect, id, check) }, 30*time.Second, 100*time.Millisecond)
}

// requireNever fails if the cluster's records satisfy condition at any point
// during settleTime.
func (e controlPlaneTestEnv) requireNever(t *testing.T, id uuid.UUID, condition func(db.Cluster, []db.Node) bool, msg string) {
	t.Helper()
	ctx := t.Context()
	require.Never(t, func() bool {
		cluster, err := e.database.GetCluster(ctx, id)
		if err != nil {
			return true
		}
		nodes, err := e.database.ListNodes(ctx, db.NodeFilters{ClusterID: &id, ControlPlane: ptr.To(true)})
		return err != nil || condition(cluster, nodes)
	}, settleTime, 50*time.Millisecond, msg)
}

func (e controlPlaneTestEnv) check(ctx context.Context, t require.TestingT, id uuid.UUID, check func(require.TestingT, db.Cluster, []db.Node)) {
	cluster, err := e.database.GetCluster(ctx, id)
	require.NoError(t, err)
	nodes, err := e.database.ListNodes(ctx, db.NodeFilters{ClusterID: &id, ControlPlane: ptr.To(true)})
	require.NoError(t, err)
	check(t, cluster, nodes)
}
