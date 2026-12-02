//go:build integration_test

// SPDX-License-Identifier: Apache-2.0

// These fixtures compare public HTTP responses and canonical datastore state.

package publicapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"text/template"

	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/dsx-ai-factory/cluster-api-provider-nico/pkg/test/fixture"
	v1 "github.com/dsx-ai-factory/nvke/management-engine/apis/v1"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

// TestPublicAPI runs the operator and tenant API fixture suites against envtest.
func TestPublicAPI(t *testing.T) {
	t.Setenv("USE_EXISTING_CLUSTER", "false")
	gomega.RegisterFailHandler(ginkgo.Fail)
	ginkgo.RunSpecs(t, "Public API Suite")
}

type fixtureRequest struct {
	Method  string          `json:"method"`
	Path    string          `json:"path"`
	Headers http.Header     `json:"headers"`
	Body    json.RawMessage `json:"body,omitempty"`
	Name    string          `json:"name,omitempty"`
}

type fixtureResponse struct {
	StatusCode int         `json:"statusCode"`
	Headers    http.Header `json:"headers"`
	Body       any         `json:"body"`
}

var _ = fixture.DescribeCaseSet(publicAPICaseSet("Operator API", "operator-", Operator(),
	func() []client.ObjectList {
		return []client.ObjectList{&v1.MachineImageList{}, &v1.ClusterReleaseList{}}
	}))

var _ = fixture.DescribeCaseSet(publicAPICaseSet("Tenant cluster API", "tenant-cluster-", Tenant(),
	func() []client.ObjectList {
		return []client.ObjectList{&v1.NVKEClusterList{}}
	}))

// publicAPICaseSet configures isolated API fixtures with optional operator setup requests
// and golden comparisons for a single request or a request batch.
func publicAPICaseSet(
	description, prefix string,
	surface Surface,
	compareObjects func() []client.ObjectList,
) fixture.CaseSet {
	return fixture.CaseSet{
		Description:          description,
		DirPrefix:            prefix,
		MaskExpectedMetadata: true,
		SchemeFn: func() *runtime.Scheme {
			scheme := runtime.NewScheme()
			gomega.Expect(corev1.AddToScheme(scheme)).To(gomega.Succeed())
			gomega.Expect(v1.AddToScheme(scheme)).To(gomega.Succeed())
			return scheme
		},
		EnvironmentFn: func(*fixture.Case) *envtest.Environment {
			return &envtest.Environment{
				CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
				ErrorIfCRDPathMissing: true,
				UseExistingCluster:    new(false),
			}
		},
		CompareObjects: compareObjects,
		Setup: func(ctx ginkgo.SpecContext, tc *fixture.Case, _ fixture.CaseSet) {
			if tc.HasInput("input_client_objects.yaml") {
				gomega.Expect(tc.CreateObjects(ctx)).To(gomega.Succeed())
			}
		},
		DefineSteps: func(tc *fixture.Case, _ fixture.CaseSet) {
			ginkgo.It("serves the fixture request", func(ctx ginkgo.SpecContext) {
				server := newPublicAPIFixtureServer(tc, surface)

				if data, exists := tc.Input("input_setup.yaml"); exists {
					setupServer := server
					if surface.Name == tenantSurface {
						setupServer = newPublicAPIFixtureServer(tc, Operator())
					}
					var setup []fixtureRequest
					gomega.Expect(yaml.UnmarshalStrict([]byte(data), &setup)).To(gomega.Succeed())
					for _, input := range setup {
						response, err := sendRequest(ctx, setupServer, input, nil)
						gomega.Expect(err).NotTo(gomega.HaveOccurred())
						gomega.Expect(response.StatusCode).To(gomega.BeNumerically(">=", http.StatusOK),
							"setup %s %s", input.Method, input.Path)
						gomega.Expect(response.StatusCode).To(gomega.BeNumerically("<", http.StatusMultipleChoices),
							"setup %s %s: %#v", input.Method, input.Path, response.Body)
					}
				}

				if data, exists := tc.Input("input_requests.yaml"); exists {
					gomega.Expect(tc.HasInput("input_request.yaml")).To(gomega.BeFalse(), "choose a single request or a request batch")
					var inputs []fixtureRequest
					gomega.Expect(yaml.UnmarshalStrict([]byte(data), &inputs)).To(gomega.Succeed())
					gomega.Expect(inputs).NotTo(gomega.BeEmpty())
					snapshots := make([]fixtureResponse, 0, len(inputs))
					responses := map[string]fixtureResponse{}
					for _, input := range inputs {
						snapshot, err := sendRequest(ctx, server, input, responses)
						gomega.Expect(err).NotTo(gomega.HaveOccurred())
						if input.Name != "" {
							gomega.Expect(responses).NotTo(gomega.HaveKey(input.Name), "request names must be unique")
							responses[input.Name] = snapshot
						}
						snapshots = append(snapshots, snapshot)
					}
					// Preserve real UIDs and ETags until all references have been used.
					for i := range snapshots {
						normalizeFixtureResponse(&snapshots[i])
					}
					tc.AddGolden("expected_responses.yaml", func(context.Context) (string, error) {
						data, err := yaml.Marshal(snapshots)
						return string(data), err
					})
					return
				}

				data, exists := tc.Input("input_request.yaml")
				gomega.Expect(exists).To(gomega.BeTrue())
				var input fixtureRequest
				gomega.Expect(yaml.UnmarshalStrict([]byte(data), &input)).To(gomega.Succeed())
				snapshot, err := sendRequest(ctx, server, input, nil)
				gomega.Expect(err).NotTo(gomega.HaveOccurred())

				tc.AddGolden("expected_response.yaml", func(context.Context) (string, error) {
					normalizeFixtureResponse(&snapshot)
					data, err := yaml.Marshal(snapshot)
					return string(data), err
				})
			})
		},
	}
}

// newPublicAPIFixtureServer mounts the selected API routes with request limits.
// It registers cleanup and leaves redirects visible to test assertions.
func newPublicAPIFixtureServer(tc *fixture.Case, surface Surface) *httptest.Server {
	mux := http.NewServeMux()
	config := resource.ClientConfig{Datastore: tc.Config, Surface: surface.Name}
	if surface.Name == tenantSurface {
		config.Namespace = func(context.Context) (string, error) { return "org-a", nil }
	}
	for _, registration := range surface.Registrations {
		gomega.Expect(registration.Mount(mux, config)).To(gomega.Succeed())
	}
	server := httptest.NewServer(resource.WithLimits(mux, resource.ServerOptions{Naming: config.Naming}))
	ginkgo.DeferCleanup(server.Close)
	server.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return server
}

// normalizeFixtureResponse replaces volatile values in place for stable goldens.
// It omits Content-Length when masking a nonempty pagination token.
func normalizeFixtureResponse(snapshot *fixtureResponse) {
	for name, value := range map[string]string{"ETag": `"RESOURCE_VERSION"`, "Date": "DATE"} {
		values := snapshot.Headers.Values(name)
		for i := range values {
			values[i] = value
		}
	}
	body, _ := snapshot.Body.(map[string]any)
	if pageKey, ok := body["page_key"].(string); ok && pageKey != "" {
		body["page_key"] = "PAGE_KEY"
		snapshot.Headers.Del("Content-Length")
	}
	items, _ := body["items"].([]any)
	for _, item := range append([]any{body}, items...) {
		object, ok := item.(map[string]any)
		if !ok {
			continue
		}
		metadata, ok := object["metadata"].(map[string]any)
		if !ok {
			continue
		}
		if metadata["uid"] != nil {
			metadata["uid"] = "UID"
		}
		if metadata["creation_timestamp"] != nil {
			metadata["creation_timestamp"] = "1970-01-01T00:00:00Z"
		}
		if metadata["deletion_timestamp"] != nil {
			metadata["deletion_timestamp"] = "1970-01-01T00:00:00Z"
		}
	}
}

// sendRequest sends a fixture request and captures its response for golden comparison.
// Path and header templates can use named responses. The {{etag}} template reads the target's current ETag.
func sendRequest(
	ctx context.Context,
	server *httptest.Server,
	input fixtureRequest,
	responses map[string]fixtureResponse,
) (fixtureResponse, error) {
	var snapshot fixtureResponse
	path := input.Path
	functions := template.FuncMap{
		"uid": func(name string) (string, error) {
			body, _ := responses[name].Body.(map[string]any)
			metadata, _ := body["metadata"].(map[string]any)
			uid, _ := metadata["uid"].(string)
			if uid == "" {
				return "", fmt.Errorf("response %q has no UID", name)
			}
			return uid, nil
		},
		"etag": func(names ...string) (string, error) {
			if len(names) != 0 {
				if len(names) != 1 || responses[names[0]].Headers.Get("ETag") == "" {
					return "", fmt.Errorf("etag requires one named response with an ETag: %v", names)
				}
				return responses[names[0]].Headers.Get("ETag"), nil
			}
			target, _, _ := strings.Cut(path, "?")
			current, err := sendRequest(ctx, server, fixtureRequest{Method: http.MethodGet, Path: target}, nil)
			if err != nil {
				return "", fmt.Errorf("resolve ETag: %w", err)
			}
			return current.Headers.Get("ETag"), nil
		},
	}
	render := func(name, value string) (string, error) {
		parsed, err := template.New(name).Funcs(functions).Parse(value)
		if err != nil {
			return "", fmt.Errorf("parse %s: %w", name, err)
		}
		var rendered bytes.Buffer
		if err := parsed.Execute(&rendered, nil); err != nil {
			return "", fmt.Errorf("render %s: %w", name, err)
		}
		return rendered.String(), nil
	}
	var err error
	path, err = render("path", path)
	if err != nil {
		return snapshot, err
	}
	request, err := http.NewRequestWithContext(ctx, input.Method, server.URL+path, bytes.NewReader(input.Body))
	if err != nil {
		return snapshot, fmt.Errorf("create request: %w", err)
	}
	for name, values := range input.Headers {
		for _, value := range values {
			rendered, err := render(name, value)
			if err != nil {
				return snapshot, err
			}
			request.Header.Add(name, rendered)
		}
	}
	response, err := server.Client().Do(request)
	if err != nil {
		return snapshot, fmt.Errorf("send request: %w", err)
	}
	data, readErr := io.ReadAll(response.Body)
	closeErr := response.Body.Close()
	if readErr != nil {
		return snapshot, fmt.Errorf("read response: %w", readErr)
	}
	if closeErr != nil {
		return snapshot, fmt.Errorf("close response: %w", closeErr)
	}
	snapshot.StatusCode, snapshot.Headers = response.StatusCode, response.Header.Clone()
	if len(data) != 0 {
		if err := json.Unmarshal(data, &snapshot.Body); err != nil {
			snapshot.Body = string(data)
		}
	}
	return snapshot, nil
}
