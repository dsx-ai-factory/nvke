// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package hack

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

func TestChartAPIModes(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		tenant, operator, state, manager, remote bool
	}{
		{"tenant only", true, false, false, false, false},
		{"operator only", false, true, false, false, false},
		{"both with state", true, true, true, false, false},
		{"all components", true, true, true, true, false},
		{"remote APIs", true, true, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := func() map[string]any {
				v := map[string]any{"enabled": true}
				if tc.remote {
					v["stateAccess"] = map[string]any{
						"mode": "remote", "context": "datastore",
						"kubeconfigSecret": map[string]any{"name": "api-client", "key": "config"},
					}
				}
				return v
			}
			values := map[string]any{
				"controller": map[string]any{"enabled": tc.manager},
				"manager":    map[string]any{"infrastructureTemplateConfigMap": "infra"},
				"state":      map[string]any{"enabled": tc.state},
				"metrics":    map[string]any{"enabled": false},
				"prometheus": map[string]any{"enabled": false},
			}
			if tc.tenant {
				values["tenantAPI"] = api()
			}
			if tc.operator {
				values["operatorAPI"] = api()
			}
			data, err := json.Marshal(values)
			if err != nil {
				t.Fatal(err)
			}
			objects, output, err := renderChart(t, string(data))
			if err != nil {
				t.Fatalf("render: %v\n%s", err, output)
			}
			count := 0
			if tc.tenant {
				count++
			}
			if tc.operator {
				count++
			}
			want := count
			if tc.manager {
				want++
			}
			if got := len(objectsOfKind(objects, "Deployment")); got != want {
				t.Fatalf("Deployments=%d want %d", got, want)
			}
			if got := len(objectsOfKind(objects, "Service")); got != count {
				t.Fatalf("Services=%d want %d", got, count)
			}
			identities := map[string]bool{}
			for _, surface := range []string{"tenant", "operator"} {
				enabled := (surface == "tenant" && tc.tenant) || (surface == "operator" && tc.operator)
				if !enabled {
					continue
				}
				name := "cluster-service-" + surface + "-api"
				deployment := apiObject(t, objects, "Deployment", name)
				sa := checkAPIPod(t, objects, deployment, tc.remote)
				if identities[sa] {
					t.Fatal("APIs share an identity")
				}
				identities[sa] = true
				checkAPIService(t, objects, deployment)
			}
			if tc.state && tc.tenant {
				binding := apiObject(t, objects, "ClusterRoleBinding", "cluster-service-tenant-api")
				subjects := binding.Object["subjects"].([]any)
				if len(subjects) != 1 || subjects[0].(map[string]any)["name"] != "cluster-service-tenant-api" {
					t.Fatal(subjects)
				}
				assertTenantAPIPermissions(t, objects)
			}
			if tc.state && tc.operator {
				apiObject(t, objects, "ClusterRoleBinding", "cluster-service-operator-api")
			}
			for _, kind := range []string{"Secret", "HTTPRoute", "Gateway"} {
				if len(objectsOfKind(objects, kind)) != 0 {
					t.Fatalf("unexpected %s", kind)
				}
			}
		})
	}
}

func apiObject(t *testing.T, objects []unstructured.Unstructured, kind, name string) unstructured.Unstructured {
	t.Helper()
	for _, o := range objects {
		if o.GetKind() == kind && o.GetName() == name {
			return o
		}
	}
	t.Fatalf("missing %s %s", kind, name)
	return unstructured.Unstructured{}
}

func TestChartAPIValidation(t *testing.T) {
	for _, tc := range []struct{ name, values, want string }{
		{"tenant namespace", `{"tenantAPI":{"enabled":true,"args":["--namespace=tenant-a"]}}`,
			"tenantAPI does not support --namespace"},
		{"operator namespace", `{"operatorAPI":{"enabled":true,"args":["--namespace=tenant-a"]}}`,
			"operatorAPI does not support --namespace"},
		{"legacy tenant bindings", `{"state":{"rbac":{"tenantAPIBindings":[]}}}`, "use state.rbac.tenantAPISubjects"},
		{"missing image",
			`{"operatorAPI":{"enabled":true,"image":{"repository":""}}}`,
			"operatorAPI.image.repository is required"},
		{"remote secret", `{"operatorAPI":{"enabled":true,"stateAccess":{"mode":"remote"}}}`, "kubeconfigSecret.name"},
		{"remote key", `{
  "operatorAPI": {
    "enabled": true,
    "stateAccess": {
      "mode": "remote",
      "kubeconfigSecret": {
        "name": "client",
        "key": ""
      }
    }
  }
}`, "kubeconfigSecret.key"},
		{"local credentials",
			`{"operatorAPI":{"enabled":true,"stateAccess":{"kubeconfigSecret":{"name":"client"}}}}`,
			"inCluster access"},
		{"local context", `{"operatorAPI":{"enabled":true,"stateAccess":{"context":"elsewhere"}}}`, "inCluster access"},
		{"missing mode", `{"operatorAPI":{"enabled":true,"stateAccess":{"mode":null}}}`, "missing property 'mode'"},
		{"missing access", `{"tenantAPI":{"enabled":true,"stateAccess":null}}`,
			"missing property 'stateAccess'"},
		{"invalid mode", `{"operatorAPI":{"enabled":true,"stateAccess":{"mode":"other"}}}`, "mode"},
		{"existing identity", `{"operatorAPI":{"enabled":true,"serviceAccount":{"create":false}}}`, "serviceAccount.name"},
		{"invalid port", `{"operatorAPI":{"enabled":true,"service":{"port":0}}}`, "port"},
		{"auth config conflict", `{"tenantAPI":{"enabled":true,"authentication":{
 "config":{"audiences":["test"]},"existingConfigMap":"auth"}}}`, "not both"},
		{"auth flag conflict", `{"tenantAPI":{"enabled":true,"authentication":{"existingConfigMap":"auth"},
 "args":["--auth-config=other"]}}`, "chart-managed"},
		{"authz without authn", `{"operatorAPI":{"enabled":true,"authorization":{"existingConfigMap":"policy"}}}`,
			"authorization requires authentication"},
		{"auth positional argument", `{"tenantAPI":{"enabled":true,"authentication":{"existingConfigMap":"auth"},
 "args":["--"]}}`, "--flag=value"},
		{"auth mount conflict", `{"tenantAPI":{"enabled":true,"authentication":{"existingConfigMap":"auth"},
 "extraVolumeMounts":[{"name":"custom","mountPath":"/etc/cluster-service-authentication"}]}}`, "chart-managed"},
		{"invalid replicas", `{"operatorAPI":{"enabled":true,"replicas":0}}`, "replicas"},
		{"protected flag", `{"operatorAPI":{"enabled":true,"args":["--kubeconfig=other"]}}`, "named chart values"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var values map[string]any
			if err := json.Unmarshal([]byte(tc.values), &values); err != nil {
				t.Fatal(err)
			}
			values["controller"] = map[string]any{"enabled": false}
			data, err := json.Marshal(values)
			if err != nil {
				t.Fatal(err)
			}
			_, out, err := renderChart(t, string(data))
			if err == nil || !strings.Contains(out, tc.want) {
				t.Fatalf("expected %q error: %v\n%s", tc.want, err, out)
			}
		})
	}
}

func TestChartAPIOverrides(t *testing.T) {
	objects, out, err := renderChart(t, `{
  "controller": {
    "enabled": false
  },
  "state": {
    "enabled": false
  },
  "operatorAPI": {
    "enabled": true,
    "image": {
      "repository": "example.invalid/operator@sha256:abc"
    },
    "replicas": 2,
    "resources": {
      "requests": {
        "cpu": "75m"
      }
    },
    "nodeSelector": {
      "pool": "api"
    },
    "readinessProbe": {
      "initialDelaySeconds": 19
    },
    "service": {
      "port": 8181
    },
    "serviceAccount": {
      "create": false,
      "name": "existing-api"
    },
    "extraVolumes": [
      {
        "name": "settings",
        "configMap": {
          "name": "api-settings"
        }
      }
    ],
    "extraVolumeMounts": [
      {
        "name": "settings",
        "mountPath": "/etc/settings"
      }
    ]
  }
}`)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	d := apiObject(t, objects, "Deployment", "cluster-service-operator-api")
	c, _, _ := unstructured.NestedSlice(d.Object, "spec", "template", "spec", "containers")
	container := c[0].(map[string]any)
	if container["image"] != "example.invalid/operator@sha256:abc" {
		t.Fatal(container["image"])
	}
	cpu, _, _ := unstructured.NestedString(container, "resources", "requests", "cpu")
	if cpu != "75m" {
		t.Fatal(cpu)
	}
	delay, _, _ := unstructured.NestedInt64(container, "readinessProbe", "initialDelaySeconds")
	if delay != 19 {
		t.Fatal(delay)
	}
	replicas, _, _ := unstructured.NestedInt64(d.Object, "spec", "replicas")
	if replicas != 2 {
		t.Fatal(replicas)
	}
	pool, _, _ := unstructured.NestedString(d.Object, "spec", "template", "spec", "nodeSelector", "pool")
	if pool != "api" {
		t.Fatal(pool)
	}
	if len(objectsOfKind(objects, "ServiceAccount")) != 0 {
		t.Fatal("created existing identity")
	}
	if len(container["volumeMounts"].([]any)) != 1 {
		t.Fatal(container)
	}
	service := apiObject(t, objects, "Service", "cluster-service-operator-api")
	p, _, _ := unstructured.NestedSlice(service.Object, "spec", "ports")
	if p[0].(map[string]any)["port"] != int64(8181) {
		t.Fatal(p)
	}
}

func checkAPIPod(
	t *testing.T,
	objects []unstructured.Unstructured,
	deployment unstructured.Unstructured,
	remote bool,
) string {
	t.Helper()
	pod, _, _ := unstructured.NestedMap(deployment.Object, "spec", "template", "spec")
	sa := pod["serviceAccountName"].(string)
	apiObject(t, objects, "ServiceAccount", sa)
	if pod["automountServiceAccountToken"] != !remote {
		t.Fatalf("token mount: %v", pod)
	}
	containers := pod["containers"].([]any)
	c := containers[0].(map[string]any)
	args := fmt.Sprint(c["args"])
	if !strings.Contains(args, "--listen=:8080") {
		t.Fatal(args)
	}
	if strings.Contains(args, "--namespace") {
		t.Fatal(args)
	}
	if strings.Contains(args, "tenant-test") {
		t.Fatal("development tenant leaked")
	}
	volumes, _, _ := unstructured.NestedSlice(pod, "volumes")
	mounts, _, _ := unstructured.NestedSlice(c, "volumeMounts")
	if remote {
		contextSet := strings.Contains(args, "--context=datastore")
		if !contextSet || !strings.Contains(args, "--kubeconfig=/etc/cluster-service/kubeconfig") {
			t.Fatal(args)
		}
		if len(volumes) != 1 || len(mounts) != 1 {
			t.Fatalf("remote volume/mount: %v %v", volumes, mounts)
		}
		if mounts[0].(map[string]any)["readOnly"] != true {
			t.Fatal("writable kubeconfig")
		}
		secret := volumes[0].(map[string]any)["secret"].(map[string]any)
		if secret["secretName"] != "api-client" || secret["items"].([]any)[0].(map[string]any)["key"] != "config" {
			t.Fatal(secret)
		}
	} else if len(volumes) != 0 || len(mounts) != 0 {
		t.Fatal("local API needs no credential Secret")
	}

	return sa
}

func checkAPIService(t *testing.T, objects []unstructured.Unstructured, deployment unstructured.Unstructured) {
	t.Helper()
	name := deployment.GetName()
	service := apiObject(t, objects, "Service", name)
	selector, _, _ := unstructured.NestedStringMap(service.Object, "spec", "selector")
	labels, _, _ := unstructured.NestedStringMap(deployment.Object, "spec", "template", "metadata", "labels")
	ds, _, _ := unstructured.NestedStringMap(deployment.Object, "spec", "selector", "matchLabels")
	if !reflect.DeepEqual(selector, ds) {
		t.Fatalf("Service selector differs: %v %v", selector, ds)
	}
	for k, v := range selector {
		if labels[k] != v {
			t.Fatal("selector does not match pod")
		}
	}
	for _, other := range objectsOfKind(objects, "Deployment") {
		if other.GetName() == name {
			continue
		}
		ol, _, _ := unstructured.NestedStringMap(other.Object, "spec", "template", "metadata", "labels")
		matches := true
		for k, v := range selector {
			matches = matches && ol[k] == v
		}
		if matches {
			t.Fatal("Service selects another workload")
		}
	}
	ports, _, _ := unstructured.NestedSlice(service.Object, "spec", "ports")
	p := ports[0].(map[string]any)
	if p["name"] != "http" || p["targetPort"] != "http" || p["port"] != int64(8080) {
		t.Fatal(p)
	}
	typ, _, _ := unstructured.NestedString(service.Object, "spec", "type")
	if typ != "ClusterIP" {
		t.Fatal(typ)
	}
}

func TestChartAPIReleaseIsolation(t *testing.T) {
	values := `{"controller":{"enabled":false},"operatorAPI":{"enabled":true}}`
	first, out, err := renderChartRelease(t, "first", values)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	second, out, err := renderChartRelease(t, "second", values)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	service := apiObject(t, first, "Service", "first-cluster-service-operator-api")
	pod := apiObject(t, second, "Deployment", "second-cluster-service-operator-api")
	selector, _, _ := unstructured.NestedStringMap(service.Object, "spec", "selector")
	labels, _, _ := unstructured.NestedStringMap(pod.Object, "spec", "template", "metadata", "labels")
	if selector["app.kubernetes.io/instance"] == labels["app.kubernetes.io/instance"] {
		t.Fatal("Service selects another release")
	}
}

func TestChartAPIExamples(t *testing.T) {
	for _, name := range []string{"all-components", "remote-apis"} {
		t.Run(name, func(t *testing.T) {
			data, err := os.ReadFile("../config/samples/" + name + "-values.yaml")
			if err != nil {
				t.Fatal(err)
			}
			data, err = yaml.YAMLToJSON(data)
			if err != nil {
				t.Fatal(err)
			}
			objects, out, err := renderChart(t, string(data))
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			want := 2
			if name == "all-components" {
				want = 3
			}
			if len(objectsOfKind(objects, "Deployment")) != want {
				t.Fatal("example omitted workloads")
			}
			tenant := apiObject(t, objects, "Deployment", "cluster-service-tenant-api")
			containers, _, _ := unstructured.NestedSlice(tenant.Object, "spec", "template", "spec", "containers")
			if strings.Contains(fmt.Sprint(containers[0].(map[string]any)["args"]), "--namespace") {
				t.Fatal("example uses the removed namespace flag")
			}
		})
	}
}

func TestChartAPIBindingMerge(t *testing.T) {
	objects, out, err := renderChart(t, `{
 "controller":{"enabled":false},
 "tenantAPI":{"enabled":true},
 "state":{"rbac":{"tenantAPISubjects":[
 {"kind":"ServiceAccount","name":"existing","namespace":"other"}
 ]}}
 }`)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	binding := apiObject(t, objects, "ClusterRoleBinding", "cluster-service-tenant-api")
	if len(binding.Object["subjects"].([]any)) != 2 {
		t.Fatal(binding.Object["subjects"])
	}
	if len(objectsOfKind(objects, "Role")) != 1 {
		t.Fatal("tenant permissions are not a single ClusterRole")
	}
}

func TestChartAPILongNamesAndDistinctIdentities(t *testing.T) {
	values := map[string]any{
		"controller":       map[string]any{"enabled": false},
		"nameOverride":     strings.Repeat("a", 63),
		"fullnameOverride": strings.Repeat("b", 63),
		"tenantAPI":        map[string]any{"enabled": true},
		"operatorAPI":      map[string]any{"enabled": true},
	}
	data, err := json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	objects, out, err := renderChart(t, string(data))
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, obj := range objectsOfKind(objects, "Deployment") {
		if len(obj.GetName()) > 63 {
			t.Fatal(obj.GetName())
		}
		labels, _, _ := unstructured.NestedStringMap(obj.Object, "spec", "template", "metadata", "labels")
		for _, value := range labels {
			if errors := validation.IsValidLabelValue(value); len(errors) > 0 {
				t.Fatal(errors)
			}
		}
		checkAPIService(t, objects, obj)
	}
	shared := map[string]any{
		"enabled":        true,
		"serviceAccount": map[string]any{"name": "shared"},
	}
	values = map[string]any{"controller": map[string]any{"enabled": false}, "tenantAPI": shared, "operatorAPI": shared}
	data, err = json.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	_, out, err = renderChart(t, string(data))
	if err == nil || !strings.Contains(out, "distinct ServiceAccounts") {
		t.Fatalf("%v: %s", err, out)
	}
}

func TestChartAPIIdentityStrings(t *testing.T) {
	for _, key := range []string{"tenantAPI", "operatorAPI"} {
		for _, name := range []string{"123", "true"} {
			for _, create := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/create=%t", key, name, create), func(t *testing.T) {
					values := map[string]any{
						"controller": map[string]any{"enabled": false},
						key: map[string]any{"enabled": true,
							"serviceAccount": map[string]any{"create": create, "name": name}},
					}
					data, err := json.Marshal(values)
					if err != nil {
						t.Fatal(err)
					}
					objects, out, err := renderChart(t, string(data))
					if err != nil {
						t.Fatalf("render: %v\n%s", err, out)
					}
					deployments := objectsOfKind(objects, "Deployment")
					if len(deployments) != 1 {
						t.Fatal("expected one API Deployment")
					}
					account, _, err := unstructured.NestedString(deployments[0].Object,
						"spec", "template", "spec", "serviceAccountName")
					if err != nil || account != name {
						t.Fatalf("account=%q error=%v", account, err)
					}
					accounts := objectsOfKind(objects, "ServiceAccount")
					if create {
						if len(accounts) != 1 || accounts[0].GetName() != name {
							t.Fatal("created identity lost its string name")
						}
					} else if len(accounts) != 0 {
						t.Fatal("created an existing identity")
					}
				})
			}
		}
	}
}

func TestChartAPINullEnabledDoesNotInstallPartialWorkloads(t *testing.T) {
	objects, out, err := renderChart(t, `{
 "controller":{"enabled":false},"tenantAPI":{"enabled":null},"operatorAPI":{"enabled":null}
 }`)
	if err != nil {
		t.Fatalf("render: %v\n%s", err, out)
	}
	for _, kind := range []string{"Deployment", "Service", "ServiceAccount"} {
		if len(objectsOfKind(objects, kind)) != 0 {
			t.Fatalf("null API switches rendered %s", kind)
		}
	}
}

func TestChartTenantRoute(t *testing.T) {
	values := `{"controller":{"enabled":false},"state":{"enabled":false},
 "tenantAPI":{"enabled":true,"service":{"port":8181},
 "args":["--auth-config=/etc/auth/authentication.yaml"],
 "route":{"enabled":true,"hostname":"api.example.com",
 "parentRef":{"name":"shared","namespace":"gateway-control","sectionName":"https"}},
 "networkPolicy":{"gatewayNamespace":"gateway-pods","gatewayPodSelector":{"app":"gateway"}}},
 "operatorAPI":{"enabled":true}}`
	objects, out, err := renderChart(t, values)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if len(objectsOfKind(objects, "HTTPRoute")) != 1 || len(objectsOfKind(objects, "NetworkPolicy")) != 2 {
		t.Fatal("expected one tenant route and separate API policies")
	}
	route := apiObject(t, objects, "HTTPRoute", "cluster-service-tenant-api")
	wantSpec := map[string]any{
		"parentRefs": []any{map[string]any{"name": "shared", "namespace": "gateway-control", "sectionName": "https"}},
		"hostnames":  []any{"api.example.com"},
		"rules": []any{map[string]any{
			"matches":     []any{map[string]any{"path": map[string]any{"type": "PathPrefix", "value": "/v1/"}}},
			"backendRefs": []any{map[string]any{"name": "cluster-service-tenant-api", "port": int64(8181)}},
		}},
	}
	if route.GetNamespace() != "runtime" || !reflect.DeepEqual(route.Object["spec"], wantSpec) {
		t.Fatalf("route does not match the configured Gateway and tenant Service: %v", route.Object)
	}
	for _, surface := range []string{"tenant", "operator"} {
		name := "cluster-service-" + surface + "-api"
		policy := apiObject(t, objects, "NetworkPolicy", name)
		deployment := apiObject(t, objects, "Deployment", name)
		selector, _, _ := unstructured.NestedStringMap(policy.Object, "spec", "podSelector", "matchLabels")
		labels, _, _ := unstructured.NestedStringMap(deployment.Object, "spec", "template", "metadata", "labels")
		for key, value := range selector {
			if labels[key] != value {
				t.Fatalf("policy does not select %s: %v", surface, selector)
			}
		}
		if selector["app.kubernetes.io/component"] != surface+"-api" ||
			selector["app.kubernetes.io/instance"] != "cluster-service" {
			t.Fatal("policy must select only this release's API surface")
		}
		ingress, _, _ := unstructured.NestedSlice(policy.Object, "spec", "ingress")
		if surface == "operator" {
			if len(ingress) != 0 {
				t.Fatal("operator ingress must default to deny")
			}
			continue
		}
		wantIngress := []any{map[string]any{
			"from": []any{map[string]any{
				"namespaceSelector": map[string]any{
					"matchLabels": map[string]any{"kubernetes.io/metadata.name": "gateway-pods"},
				},
				"podSelector": map[string]any{"matchLabels": map[string]any{"app": "gateway"}},
			}},
			"ports": []any{map[string]any{"protocol": "TCP", "port": "http"}},
		}}
		if !reflect.DeepEqual(ingress, wantIngress) {
			t.Fatalf("unexpected tenant ingress: %v", ingress)
		}
	}
	internal := strings.Replace(values, `"operatorAPI":{"enabled":true}`,
		`"operatorAPI":{"enabled":true,"networkPolicy":{"allowedNamespaces":["operations"]}}`, 1)
	objects, out, err = renderChart(t, internal)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	policy := apiObject(t, objects, "NetworkPolicy", "cluster-service-operator-api")
	ingress, _, _ := unstructured.NestedSlice(policy.Object, "spec", "ingress")
	if len(ingress) != 1 || !strings.Contains(fmt.Sprint(ingress), "operations") ||
		strings.Contains(fmt.Sprint(ingress), "gateway-pods") {
		t.Fatalf("unexpected internal operator allowance: %v", ingress)
	}
	for _, tc := range []struct{ name, old, replacement, want string }{
		{"missing auth", `--auth-config=/etc/auth/authentication.yaml`, `--field-naming=snake_case`, "--auth-config"},
		{"empty auth", `--auth-config=/etc/auth/authentication.yaml`, `--auth-config=`, "--auth-config"},
		{"positional arg", `["--auth-config=/etc/auth/authentication.yaml"]`,
			`["--","--auth-config=/etc/auth/authentication.yaml"]`, "--flag=value"},
		{"duplicate auth", `["--auth-config=/etc/auth/authentication.yaml"]`,
			`["--auth-config=/etc/auth/authentication.yaml","--auth-config="]`, "--auth-config"},
		{"operator Gateway access", `"operatorAPI":{"enabled":true}`,
			`"operatorAPI":{"enabled":true,"networkPolicy":{"allowedNamespaces":["gateway-pods"]}}`, "must not include"},
		{"missing host", `api.example.com`, ``, "route.hostname"},
		{"missing Gateway", `"name":"shared"`, `"name":""`, "parentRef.name"},
		{"missing listener", `"sectionName":"https"`, `"sectionName":""`, "parentRef.sectionName"},
		{"missing peer", `"gatewayNamespace":"gateway-pods"`, `"gatewayNamespace":""`, "gatewayNamespace"},
		{"missing pod selector", `"gatewayPodSelector":{"app":"gateway"}`,
			`"gatewayPodSelector":{}`, "gatewayPodSelector"},
		{"invalid pod labels", `"gatewayPodSelector":{"app":"gateway"}`,
			`"gatewayPodSelector":{"app":123}`, "gatewayPodSelector"},
		{"API disabled", `"tenantAPI":{"enabled":true`, `"tenantAPI":{"enabled":false`, "tenantAPI.enabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, output, err := renderChart(t, strings.Replace(values, tc.old, tc.replacement, 1))
			if err == nil || !strings.Contains(output, tc.want) {
				t.Fatalf("expected %s: %v\n%s", tc.want, err, output)
			}
		})
	}
}

// TestChartAPIAuthConfiguration covers both generated configuration and externally owned bundles.
func TestChartAPIAuthConfiguration(t *testing.T) {
	for _, surface := range []string{"tenant", "operator"} {
		for _, external := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/external=%t", surface, external), func(t *testing.T) {
				api := map[string]any{"enabled": true}
				for _, kind := range []string{"authentication", "authorization"} {
					setting := map[string]any{"existingConfigMap": surface + "-" + kind}
					if !external {
						data, err := os.ReadFile("../config/auth/" + surface + "/" + kind + ".yaml")
						require.NoError(t, err)
						config := map[string]any{}
						require.NoError(t, yaml.Unmarshal(data, &config))
						setting = map[string]any{"config": config}
					}
					api[kind] = setting
				}
				if external {
					api["stateAccess"] = map[string]any{"mode": "remote",
						"kubeconfigSecret": map[string]any{"name": "datastore", "key": "config"}}
				}
				data, err := json.Marshal(map[string]any{"controller": map[string]any{"enabled": false},
					"state": map[string]any{"enabled": false}, surface + "API": api})
				require.NoError(t, err)
				objects, out, err := renderChart(t, string(data))
				require.NoError(t, err, out)
				deployment := apiObject(t, objects, "Deployment", "cluster-service-"+surface+"-api")
				pod, _, _ := unstructured.NestedMap(deployment.Object, "spec", "template", "spec")
				container := pod["containers"].([]any)[0].(map[string]any)
				args := fmt.Sprint(container["args"])
				require.Contains(t, args, "--auth-config=/etc/cluster-service-authentication/authentication.yaml")
				require.Contains(t, args, "--authz-dir=/etc/cluster-service-authorization")
				volumes := pod["volumes"].([]any)
				mounts := container["volumeMounts"].([]any)
				want := 2
				if external {
					want++
				}
				require.Len(t, volumes, want)
				require.Len(t, mounts, want)
				for i, kind := range []string{"authentication", "authorization"} {
					index := i
					if external {
						index++
					}
					name := surface + "-" + kind
					if !external {
						name = "cluster-service-" + name
					}
					volume := volumes[index].(map[string]any)
					mount := mounts[index].(map[string]any)
					require.Equal(t, "api-"+kind, volume["name"])
					require.Equal(t, name, volume["configMap"].(map[string]any)["name"])
					require.Equal(t, map[string]any{"name": volume["name"],
						"mountPath": "/etc/cluster-service-" + kind, "readOnly": true}, mount)
					if !external {
						cm := apiObject(t, objects, "ConfigMap", name)
						files, _, _ := unstructured.NestedStringMap(cm.Object, "data")
						config := map[string]any{}
						require.NoError(t, yaml.Unmarshal([]byte(files[kind+".yaml"]), &config))
						require.Equal(t, api[kind].(map[string]any)["config"], config)
						if kind == "authorization" {
							require.NotEmpty(t, files["roles.json"])
							require.NotEmpty(t, files["policies.cedar"])
						}
					}
				}
				if external {
					require.Empty(t, objectsOfKind(objects, "ConfigMap"))
				}
				checksum, _, _ := unstructured.NestedString(deployment.Object, "spec", "template", "metadata",
					"annotations", "checksum/api-auth")
				require.Equal(t, !external, checksum != "", "inline configuration must drive a rollout checksum")
			})
		}
	}
}
