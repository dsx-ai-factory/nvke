//go:build integration_test

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"
)

// TestChartAdmissionEnforcement exercises rendered CEL policies through a real
// API server. Test identities have cluster-admin so denials come from admission.
func TestChartAdmissionEnforcement(t *testing.T) {
	for _, mode := range []string{"local", "external"} {
		t.Run(mode, func(t *testing.T) {
			values := `{"manager":{"infrastructureTemplateConfigMap":"infra"},"tenantAPI":{"enabled":true,"namespace":"org-a"}}`
			tenantUser := "system:serviceaccount:runtime:cluster-service-tenant-api"
			managerUser := "system:serviceaccount:runtime:cluster-service-controller-manager"
			var tenantGroups, managerGroups []string
			if mode == "external" {
				values = `{
  "controller":{"enabled":false},
  "manager":{"infrastructureTemplateConfigMap":"infra"},
  "state":{"rbac":{
    "subjects":[{"kind":"Group","name":"cluster-managers","apiGroup":"rbac.authorization.k8s.io"}],
    "tenantAPISubjects":[
      {"kind":"User","name":"spiffe://example.invalid/tenant-api","apiGroup":"rbac.authorization.k8s.io"},
      {"kind":"ServiceAccount","namespace":"remote","name":"tenant-api"},
      {"kind":"Group","name":"tenant-apis","apiGroup":"rbac.authorization.k8s.io"}
    ]
  }}
}`
				tenantUser = "spiffe://example.invalid/tenant-api"
				managerUser = "external-manager"
				managerGroups = []string{"cluster-managers"}
			}
			objects, output, err := renderChart(t, values)
			require.NoError(t, err, output)
			environment := &envtest.Environment{
				UseExistingCluster:    new(false),
				CRDDirectoryPaths:     []string{filepath.Join("..", "config", "crd", "bases")},
				ErrorIfCRDPathMissing: true,
			}
			cfg, err := environment.Start()
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, environment.Stop()) })
			admin, err := client.New(cfg, client.Options{})
			require.NoError(t, err)
			ctx := t.Context()
			const tenantLabel = "nvke.nvidia.com/tenant"
			for _, ns := range []corev1.Namespace{
				{Name: "org-a", Labels: map[string]string{tenantLabel: "true"}},
				{Name: "unlabeled"},
				{Name: "operator-system"},
				{Name: "false-label", Labels: map[string]string{tenantLabel: "false"}},
			} {
				require.NoError(t, admin.Create(ctx, &ns))
			}
			data, err := os.ReadFile(filepath.Join("..", "config", "samples", "service_v1_nvkecluster.yaml"))
			require.NoError(t, err)
			var sample unstructured.Unstructured
			require.NoError(t, yaml.Unmarshal(data, &sample.Object))
			sample.SetNamespace("unlabeled")
			require.NoError(t, admin.Create(ctx, &sample))
			for i := range objects {
				o := &objects[i]
				if o.GetKind() == "ValidatingAdmissionPolicy" || o.GetKind() == "ValidatingAdmissionPolicyBinding" {
					require.NoError(t, admin.Create(ctx, o))
				}
			}
			asUser := func(name string, groups []string) client.Client {
				t.Helper()
				require.NoError(t, admin.Create(ctx, &rbacv1.ClusterRoleBinding{
					GenerateName: "admission-test-",
					RoleRef:      rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
					Subjects:     []rbacv1.Subject{{Kind: "User", APIGroup: rbacv1.GroupName, Name: name}},
				}))
				config := rest.CopyConfig(cfg)
				config.Impersonate = rest.ImpersonationConfig{UserName: name, Groups: groups}
				c, err := client.New(config, client.Options{})
				require.NoError(t, err)
				return c
			}
			tenant := asUser(tenantUser, tenantGroups)
			manager := asUser(managerUser, managerGroups)
			denied := func(message string, operation func() error) {
				t.Helper()
				require.EventuallyWithT(t, func(t *assert.CollectT) {
					err := operation()
					require.True(t, apierrors.IsForbidden(err), "expected admission rejection: %v", err)
					require.ErrorContains(t, err, message)
				}, 20*time.Second, 100*time.Millisecond)
			}
			createNamespace := func(c client.Client, name string, labels map[string]string) error {
				return c.Create(ctx, &corev1.Namespace{Name: name, Labels: labels}, client.DryRunAll)
			}
			for _, name := range []string{"missing-label", "default", "kube-private", "nvke-private", "management-private"} {
				labels := map[string]string{tenantLabel: "true"}
				if name == "missing-label" {
					labels = nil
				}
				denied("tenant-api may create only", func() error { return createNamespace(tenant, name, labels) })
			}
			denied("tenant-api may create only", func() error {
				return createNamespace(tenant, "wrong-label", map[string]string{tenantLabel: "false"})
			})
			require.NoError(t, createNamespace(tenant, "new-org", map[string]string{tenantLabel: "true"}))
			require.NoError(t, createNamespace(admin, "operator-owned", nil))
			if mode == "external" {
				for _, identity := range []struct {
					name   string
					groups []string
				}{
					{"system:serviceaccount:remote:tenant-api", nil}, {"group-member", []string{"tenant-apis"}},
				} {
					c := asUser(identity.name, identity.groups)
					denied("tenant-api may create only", func() error { return createNamespace(c, "missing-label", nil) })
					require.NoError(t, createNamespace(c, "new-org", map[string]string{tenantLabel: "true"}))
				}
			}
			for _, change := range []struct {
				name   string
				labels map[string]string
			}{
				{"org-a", nil}, {"org-a", map[string]string{tenantLabel: "false"}},
				{"unlabeled", map[string]string{tenantLabel: "true"}}, {"false-label", map[string]string{tenantLabel: "true"}},
			} {
				denied("tenant namespace label cannot", func() error {
					var ns corev1.Namespace
					require.NoError(t, admin.Get(ctx, client.ObjectKey{Name: change.name}, &ns))
					ns.Labels = change.labels
					return admin.Update(ctx, &ns, client.DryRunAll)
				})
			}
			var ns corev1.Namespace
			require.NoError(t, admin.Get(ctx, client.ObjectKey{Name: "org-a"}, &ns))
			ns.Labels["example.invalid/other"] = "editable"
			require.NoError(t, admin.Update(ctx, &ns, client.DryRunAll))
			for _, namespace := range []string{"unlabeled", "false-label"} {
				cluster := sample.DeepCopy()
				cluster.SetResourceVersion("")
				cluster.SetUID("")
				cluster.SetName("new-cluster")
				cluster.SetNamespace(namespace)
				denied("NVKEClusters require", func() error { return admin.Create(ctx, cluster, client.DryRunAll) })
			}
			denied("NVKEClusters require", func() error { return admin.Update(ctx, &sample, client.DryRunAll) })
			cluster := sample.DeepCopy()
			cluster.SetResourceVersion("")
			cluster.SetUID("")
			cluster.SetNamespace("org-a")
			require.NoError(t, admin.Create(ctx, cluster))
			require.NoError(t, admin.Update(ctx, cluster, client.DryRunAll))
			for _, namespace := range []string{"unlabeled", "false-label", "operator-system"} {
				denied("manager may delete only", func() error {
					return manager.Delete(ctx, &corev1.Namespace{Name: namespace}, client.DryRunAll)
				})
			}
			require.NoError(t, manager.Delete(ctx, &corev1.Namespace{Name: "org-a"}, client.DryRunAll))
			require.NoError(t, admin.Delete(ctx, &corev1.Namespace{Name: "unlabeled"}, client.DryRunAll))
		})
	}
}
