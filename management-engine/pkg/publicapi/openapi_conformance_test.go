//go:build integration_test

// SPDX-License-Identifier: Apache-2.0

// These tests check generated contracts against the existing HTTP fixtures and Kubernetes admission.

package publicapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
	"github.com/getkin/kin-openapi/routers/gorillamux"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/dsx-ai-factory/cluster-api-provider-nico/pkg/test/fixture"
	v1 "github.com/dsx-ai-factory/nvke/management-engine/apis/v1"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

// apiConformance validates fixture traffic against the contract served by the same API.
type apiConformance struct {
	server *httptest.Server
	router routers.Router
}

func newAPIConformance(datastoreConfig *rest.Config, surface Surface, naming resource.Naming) *apiConformance {
	mux := http.NewServeMux()
	config := resource.ClientConfig{Datastore: datastoreConfig, Surface: surface.Name, Naming: naming}
	if surface.Name == tenantSurface {
		config.Namespace = func(context.Context) (string, error) { return "org-a", nil }
	}
	for _, registration := range surface.Registrations {
		gomega.Expect(registration.Mount(mux, config)).To(gomega.Succeed())
	}
	mountDocumentation(mux, surface, naming, false)
	server := httptest.NewServer(resource.WithLimits(mux, resource.ServerOptions{Naming: naming}))
	ginkgo.DeferCleanup(server.Close)
	server.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := server.Client().Get(server.URL + "/openapi.yaml")
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	data, err := io.ReadAll(response.Body)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	gomega.Expect(response.Body.Close()).To(gomega.Succeed())
	gomega.Expect(response.StatusCode).To(gomega.Equal(http.StatusOK))
	gomega.Expect(response.Header.Get("Content-Type")).To(gomega.Equal("application/yaml"))
	document, err := openapi3.NewLoader().LoadFromData(data)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	router, err := gorillamux.NewRouter(document)
	gomega.Expect(err).NotTo(gomega.HaveOccurred())
	return &apiConformance{server: server, router: router}
}

// validateExchange checks the actual response and reports whether OpenAPI accepts the request.
func (api *apiConformance) validateExchange(request *http.Request, response *http.Response, body []byte) error {
	ginkgo.GinkgoHelper()
	route, pathParams, err := api.router.FindRoute(request)
	gomega.Expect(err).NotTo(gomega.HaveOccurred(), "%s %s", request.Method, request.URL.Path)
	operation := route.Operation

	// Validation can fill defaults, so it must use its own copy of the request body.
	validationRequest := request.Clone(request.Context())
	if request.GetBody != nil {
		var err error
		validationRequest.Body, err = request.GetBody()
		gomega.Expect(err).NotTo(gomega.HaveOccurred())
	}
	validationInput := &openapi3filter.RequestValidationInput{
		Request: validationRequest, PathParams: pathParams, Route: route,
		// Authentication is exercised by server tests. These fixtures check transport conformance.
		Options: &openapi3filter.Options{
			MultiError: true, IncludeResponseStatus: true, AuthenticationFunc: openapi3filter.NoopAuthenticationFunc,
		},
	}
	validationErr := openapi3filter.ValidateRequest(request.Context(), validationInput)
	label := fmt.Sprintf("%s %s -> %d %s", request.Method, request.URL.Path, response.StatusCode, body)
	validationOutput := &openapi3filter.ResponseValidationInput{
		RequestValidationInput: validationInput, Status: response.StatusCode,
		Header: response.Header, Options: validationInput.Options,
	}
	validationOutput.SetBodyBytes(body)
	gomega.Expect(openapi3filter.ValidateResponse(request.Context(), validationOutput)).To(gomega.Succeed(), label)
	documented := operation.Responses.Status(response.StatusCode)
	gomega.Expect(documented).NotTo(gomega.BeNil(), label)
	if documented.Value.Headers["ETag"] != nil {
		gomega.Expect(response.Header.Get("ETag")).NotTo(gomega.BeEmpty(), label)
	} else {
		gomega.Expect(response.Header.Get("ETag")).To(gomega.BeEmpty(), label)
	}
	if response.StatusCode < http.StatusMultipleChoices {
		gomega.Expect(validationErr).NotTo(gomega.HaveOccurred(), label)
	}
	return validationErr
}

// Reuse the catalog fixture's resources and environment for the schema conversions that need admission.
func defineOpenAPIConversions(tc *fixture.Case) {
	for _, naming := range []resource.Naming{resource.SnakeCase, resource.CamelCase} {
		ginkgo.It("matches admission and responses in "+naming.String(), func(ctx ginkgo.SpecContext) {
			operator := newAPIConformance(tc.Config, Operator(), naming)
			tenant := newAPIConformance(tc.Config, Tenant(), naming)
			source := &unstructured.Unstructured{}
			source.SetGroupVersionKind(v1.SchemeGroupVersion.WithKind("ControlPlaneClass"))
			gomega.Expect(tc.Client.Get(ctx, client.ObjectKey{Name: "standard"}, source)).To(gomega.Succeed())
			const collection = "/v1/control-plane-classes"
			for index, test := range []struct {
				path          []string
				value, stored any
				status        int
			}{
				{[]string{"controlPlane", "replicas"}, nil, nil, 422},
				{[]string{"rollout", "strategy", "type"}, nil, nil, 422},
				{[]string{"controlPlane", "replicas"}, int64(5), int64(5), 201},
			} {
				name := fmt.Sprintf("contract-%d-%d", naming, index)
				ginkgo.By(name + " " + strings.Join(test.path, "."))
				spec := runtime.DeepCopyJSON(source.Object["spec"].(map[string]any))
				gomega.Expect(unstructured.SetNestedField(spec, test.value, test.path...)).To(gomega.Succeed())
				body, err := json.Marshal(map[string]any{
					"metadata": map[string]any{"name": name},
					"spec":     fixtureWireValue(ginkgo.GinkgoT(), reflect.TypeFor[v1.ControlPlaneClassSpec](), spec, naming),
				})
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				response, err := operator.sendRequest(ctx, fixtureRequest{
					Method: http.MethodPost, Path: collection, Body: body,
					Headers: http.Header{"Content-Type": {jsonMediaType}},
				}, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(response.StatusCode).To(gomega.Equal(test.status), "%#v", response.Body)
				gomega.Expect(response.requestError == nil).To(gomega.Equal(test.status == 201))
				if test.status == 201 {
					stored := &unstructured.Unstructured{}
					stored.SetGroupVersionKind(source.GroupVersionKind())
					gomega.Expect(tc.Client.Get(ctx, client.ObjectKey{Name: name}, stored)).To(gomega.Succeed())
					value, found, err := unstructured.NestedFieldNoCopy(stored.Object, append([]string{"spec"}, test.path...)...)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					gomega.Expect(found).To(gomega.BeTrue())
					gomega.Expect(value).To(gomega.Equal(test.stored))
				}
			}
			// Kubernetes prunes this optional null. Both public projections must omit it too.
			profile := &unstructured.Unstructured{}
			profile.SetGroupVersionKind(v1.SchemeGroupVersion.WithKind("NodeProfile"))
			gomega.Expect(tc.Client.Get(ctx, client.ObjectKey{Name: "np-b34"}, profile)).To(gomega.Succeed())
			profile.SetName(fmt.Sprintf("null-support-%d", naming))
			profile.SetResourceVersion("")
			profile.SetUID("")
			profile.SetManagedFields(nil)
			gomega.Expect(unstructured.SetNestedField(profile.Object, fmt.Sprintf("null-support-%d", naming), "spec", "tag")).
				To(gomega.Succeed())
			gomega.Expect(unstructured.SetNestedField(profile.Object, nil, "spec", "lifecycle", "supportedUntil")).
				To(gomega.Succeed())
			gomega.Expect(tc.Client.Create(ctx, profile)).To(gomega.Succeed())
			for _, api := range []*apiConformance{operator, tenant} {
				for _, identifier := range []string{profile.GetName(), string(profile.GetUID())} {
					response, err := api.sendRequest(ctx, fixtureRequest{
						Method: http.MethodGet, Path: "/v1/node-profiles/" + identifier,
					}, nil)
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					gomega.Expect(response.StatusCode).To(gomega.Equal(http.StatusOK))
					_, found, err := unstructured.NestedFieldNoCopy(response.Body.(map[string]any),
						"spec", "lifecycle", naming.FieldName("supportedUntil"))
					gomega.Expect(err).NotTo(gomega.HaveOccurred())
					gomega.Expect(found).To(gomega.BeFalse())
				}
			}
			for _, test := range []struct {
				version string
				status  int
				valid   bool
			}{
				{`"000"`, 400, false}, {`"opaque-version"`, 412, true},
			} {
				ginkgo.By("If-Match: " + test.version)
				response, err := operator.sendRequest(ctx, fixtureRequest{
					Method: http.MethodDelete, Path: collection + "/standard", Headers: http.Header{"If-Match": {test.version}},
				}, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())
				gomega.Expect(response.StatusCode).To(gomega.Equal(test.status))
				gomega.Expect(response.requestError == nil).To(gomega.Equal(test.valid))
			}
		})
	}
}

// fixtureWireValue selects names from declared fields when reusing canonical source fixtures.
// Dictionary keys and scalar values belong to the caller and remain unchanged.
func fixtureWireValue(t require.TestingT, goType reflect.Type, value any, naming resource.Naming) any {
	for goType.Kind() == reflect.Pointer {
		goType = goType.Elem()
	}
	switch value := value.(type) {
	case map[string]any:
		result := map[string]any{}
		if goType.Kind() == reflect.Map {
			for key, child := range value {
				result[key] = fixtureWireValue(t, goType.Elem(), child, naming)
			}
			return result
		}
		require.Equal(t, reflect.Struct, goType.Kind())
		for field := range goType.Fields() {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if child, present := value[name]; present && field.IsExported() && name != "" && name != "-" {
				result[naming.FieldName(name)] = fixtureWireValue(t, field.Type, child, naming)
			}
		}
		require.Len(t, result, len(value), "fixture contains undeclared fields of %s", goType)
		return result
	case []any:
		result := make([]any, len(value))
		for i, child := range value {
			result[i] = fixtureWireValue(t, goType.Elem(), child, naming)
		}
		return result
	default:
		return value
	}
}
