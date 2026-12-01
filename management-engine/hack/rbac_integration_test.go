//go:build integration_test

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// TestChartRBACAuthorization asks Kubernetes to authorize the chart's actual roles
// and bindings. Caller isolation and namespace-label admission are separate checks.
func TestChartRBACAuthorization(t *testing.T) {
	objects, output, err := renderChart(t, `{
		"manager":{"infrastructureTemplateConfigMap":"infra","infrastructureTemplateNamespace":"operator-system"},
		"state":{"namespace":"state"},
		"tenantAPI":{"enabled":true,"namespace":"org-a"},
		"operatorAPI":{"enabled":true},
		"metrics":{"enabled":false},"prometheus":{"enabled":false}
	}`)
	require.NoError(t, err, output)
	environment := &envtest.Environment{UseExistingCluster: new(false)}
	environment.ControlPlane.GetAPIServer().Configure().Set("authorization-mode", "RBAC")
	cfg, err := environment.Start()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, environment.Stop()) })
	admin, err := client.New(cfg, client.Options{})
	require.NoError(t, err)
	for _, namespace := range []string{"runtime", "state", "operator-system"} {
		require.NoError(t, admin.Create(t.Context(), &corev1.Namespace{Name: namespace}))
	}
	for i := range objects {
		object := &objects[i]
		switch object.GetKind() {
		case "Role", "RoleBinding", "ClusterRole", "ClusterRoleBinding":
			require.NoError(t, admin.Create(t.Context(), object))
		}
	}
	kube, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	identities := map[string]string{
		"tenant":   "cluster-service-tenant-api",
		"operator": "cluster-service-operator-api",
		"manager":  "cluster-service-controller-manager",
	}
	const group = "service.nvke.nvidia.com"
	type permissionCheck struct {
		component, group, resource, namespace, name, verbs string
		allowed                                            bool
	}
	baseChecks := []permissionCheck{
		{"tenant", "", "namespaces", "", "org-a", "get create", true},
		{"tenant", "", "namespaces", "", "org-a", "list watch patch update delete", false},
		{"tenant", group, "nvkeclusters", "org-a", "cluster", "create get list patch delete", true},
		{"tenant", group, "nvkeclusters", "org-b", "cluster", "create get list patch delete", true},
		{"tenant", group, "nvkeclusters/status", "org-a", "cluster", "patch update", false},
		{"tenant", group, "nvkeclusters", "org-a", "cluster", "update", false},
		{"tenant", group, "controlplaneclasses", "", "standard", "get list", true},
		{"tenant", group, "clusterreleasechannels", "", "stable", "get list", true},
		{"tenant", group, "nodeprofiles", "", "workers", "get list", true},
		{"tenant", group, "clusterreleases", "", "release", "list", true},
		{"tenant", group, "machineimages", "", "image", "list", true},
		{"tenant", group, "clusterreleases", "", "release", "get create patch delete", false},
		{"tenant", group, "machineimages", "", "image", "get create patch delete", false},
		{"operator", group, "nvkeclusters", "org-a", "cluster", "create get list patch delete", false},
		{"operator", "", "namespaces", "", "org-a", "get list watch create patch update delete", false},
		{"manager", group, "nvkeclusters", "org-a", "cluster", "get list watch patch", true},
		{"manager", group, "nvkeclusters", "org-b", "cluster", "get list watch patch", true},
		{"manager", group, "nvkeclusters/status", "org-a", "cluster", "update patch", true},
		{"manager", group, "nvkeclusters", "org-a", "cluster", "create update delete", false},
		{"manager", "", "configmaps", "operator-system", "infra", "get", true},
		{"manager", "", "configmaps", "operator-system", "other", "get", false},
		{"manager", "", "configmaps", "org-a", "infra", "get", false},
		{"manager", "", "configmaps", "operator-system", "infra", "list watch create patch update delete", false},
		{"manager", "coordination.k8s.io", "leases", "state", "leader", "get create update", true},
		{"manager", "coordination.k8s.io", "leases", "org-a", "leader", "get create update", false},
		{"manager", "", "events", "state", "event", "create patch", true},
		{"manager", "", "namespaces", "", "org-a", "delete", true},
		{"manager", "", "namespaces", "", "org-a", "get list watch create patch update deletecollection", false},
	}
	catalogResources := []string{
		"clusterreleases", "machineimages", "controlplaneclasses", "clusterreleasechannels", "nodeprofiles",
	}
	checks := make([]permissionCheck, 0, len(baseChecks)+4*len(catalogResources)+3*len(identities))
	checks = append(checks, baseChecks...)
	for _, resource := range catalogResources {
		checks = append(checks,
			permissionCheck{"operator", group, resource, "", "catalog", "create get list patch delete", true},
			permissionCheck{"tenant", group, resource, "", "catalog", "create patch update delete", false},
			permissionCheck{"manager", group, resource, "", "catalog", "get list watch", true},
			permissionCheck{"manager", group, resource, "", "catalog", "create patch update delete", false},
		)
	}
	for component := range identities {
		for _, resource := range []string{"secrets", "configmaps"} {
			checks = append(checks, permissionCheck{
				component, "", resource, "org-a", "private", "get list watch create patch update delete", false,
			})
		}
		checks = append(checks, permissionCheck{
			component, "rbac.authorization.k8s.io", "clusterrolebindings", "", "binding",
			"get create patch update delete", false,
		})
	}
	for _, check := range checks {
		for verb := range strings.FieldsSeq(check.verbs) {
			name := strings.Join([]string{check.component, check.resource, check.namespace, check.name, verb}, "/")
			t.Run(name, func(t *testing.T) {
				resource, subresource, _ := strings.Cut(check.resource, "/")
				review := authorizationv1.SubjectAccessReview{
					Spec: authorizationv1.SubjectAccessReviewSpec{
						User: "system:serviceaccount:runtime:" + identities[check.component],
						ResourceAttributes: &authorizationv1.ResourceAttributes{
							Group: check.group, Resource: resource, Subresource: subresource,
							Namespace: check.namespace, Name: check.name, Verb: verb,
						},
					},
				}
				ctx := t.Context()
				require.EventuallyWithT(t, func(t *assert.CollectT) {
					result, err := kube.AuthorizationV1().SubjectAccessReviews().Create(ctx, &review, metav1.CreateOptions{})
					require.NoError(t, err)
					require.Empty(t, result.Status.EvaluationError)
					require.Equal(t, check.allowed, result.Status.Allowed, result.Status.Reason)
				}, 5*time.Second, 50*time.Millisecond)
			})
		}
	}
}
