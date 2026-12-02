//go:build integration_test

// SPDX-License-Identifier: Apache-2.0

// These fixtures compare public HTTP responses and canonical datastore state.

package publicapi

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	"github.com/dsx-ai-factory/cluster-api-provider-nico/pkg/test/fixture"
	"github.com/dsx-ai-factory/nvke/auth/authn"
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
	Caller  string          `json:"caller,omitempty"`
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
			if tc.HasInput("input_callers.yaml") {
				tc.AddGolden("expected_namespaces.yaml", func(ctx context.Context) (string, error) {
					var namespaces corev1.NamespaceList
					if err := tc.Client.List(ctx, &namespaces); err != nil {
						return "", err
					}
					names := make([]string, 0, len(namespaces.Items))
					for _, namespace := range namespaces.Items {
						names = append(names, namespace.Name)
					}
					slices.Sort(names)
					data, err := yaml.Marshal(names)
					return string(data), err
				})
			}
		},
		DefineSteps: func(tc *fixture.Case, _ fixture.CaseSet) {
			ginkgo.It("serves the fixture request", func(ctx ginkgo.SpecContext) {
				server, tokens := newPublicAPIFixtureServer(ctx, tc, surface)

				if data, exists := tc.Input("input_setup.yaml"); exists {
					setupServer, setupTokens := server, tokens
					if surface.Name == "tenant" {
						setupServer, setupTokens = newPublicAPIFixtureServer(ctx, tc, Operator())
					}
					var setup []fixtureRequest
					gomega.Expect(yaml.UnmarshalStrict([]byte(data), &setup)).To(gomega.Succeed())
					for _, input := range setup {
						response, err := sendRequest(ctx, setupServer, input, nil, setupTokens)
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
						snapshot, err := sendRequest(ctx, server, input, responses, tokens)
						gomega.Expect(err).NotTo(gomega.HaveOccurred())
						if input.Name != "" {
							gomega.Expect(responses).NotTo(gomega.HaveKey(input.Name), "request names must be unique")
							responses[input.Name] = snapshot
						}
						snapshots = append(snapshots, snapshot)
					}
					// Preserve UIDs, ETags and pagination tokens until all references have been used.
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
				snapshot, err := sendRequest(ctx, server, input, nil, tokens)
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

// newPublicAPIFixtureServer enables production authentication when input_callers.yaml is present.
// Named callers supply claims. Signing keys and tokens exist only for the test's lifetime.
func newPublicAPIFixtureServer(
	ctx context.Context,
	tc *fixture.Case,
	surface Surface,
) (*httptest.Server, map[string]string) {
	config := resource.ClientConfig{Datastore: tc.Config, Surface: surface.Name}
	if data, exists := tc.Input("input_callers.yaml"); exists {
		t := ginkgo.GinkgoT()
		var callers map[string]jwt.MapClaims
		require.NoError(t, yaml.UnmarshalStrict([]byte(data), &callers))
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		jwks, _ := newTestJWKS(key, nil)
		dir := t.TempDir()
		writeTestConfiguration(dir, surface.Name, "https://issuer.example.com", jwks)
		authenticator, err := configureAuthorization(ctx, dir, &config, surface.Registrations)
		require.NoError(t, err)
		audience := "nvke.nvidia.com"
		if surface.Name == operatorSurface {
			audience = "operator.nvke.nvidia.com"
		}
		tokens := make(map[string]string, len(callers))
		for name, claims := range callers {
			tokens[name] = mintToken(key, audience, claims)
		}
		return newAuthorizedServer(surface.Registrations, config, authenticator), tokens
	}
	mux := http.NewServeMux()
	if surface.Name == "tenant" {
		config.Namespace = func(context.Context) (string, error) { return "org-a", nil }
	}
	for _, registration := range surface.Registrations {
		gomega.Expect(registration.Mount(mux, config)).To(gomega.Succeed())
	}
	server := httptest.NewServer(resource.WithLimits(mux, resource.ServerOptions{Naming: config.Naming}))
	ginkgo.DeferCleanup(server.Close)
	server.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return server, nil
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
// Templates resolve named responses through uid, etag and pageKey. A bare etag fetches as the same caller.
func sendRequest(
	ctx context.Context,
	server *httptest.Server,
	input fixtureRequest,
	responses map[string]fixtureResponse,
	tokens map[string]string,
) (fixtureResponse, error) {
	var snapshot fixtureResponse
	headers := input.Headers.Clone()
	if input.Caller != "" {
		token, ok := tokens[input.Caller]
		if !ok {
			return snapshot, fmt.Errorf("unknown fixture caller %q", input.Caller)
		}
		if headers == nil {
			headers = http.Header{}
		}
		headers.Set("Authorization", "Bearer "+token)
	}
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
		"pageKey": func(name string) (string, error) {
			body, _ := responses[name].Body.(map[string]any)
			key, _ := body["page_key"].(string)
			if key == "" {
				return "", fmt.Errorf("response %q has no pagination token", name)
			}
			return url.QueryEscape(key), nil
		},
		"etag": func(names ...string) (string, error) {
			if len(names) != 0 {
				if len(names) != 1 || responses[names[0]].Headers.Get("ETag") == "" {
					return "", fmt.Errorf("etag requires one named response with an ETag: %v", names)
				}
				return responses[names[0]].Headers.Get("ETag"), nil
			}
			target, _, _ := strings.Cut(path, "?")
			current, err := sendRequest(ctx, server, fixtureRequest{
				Method: http.MethodGet, Path: target, Headers: http.Header{"Authorization": headers.Values("Authorization")},
			}, nil, nil)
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
	for name, values := range headers {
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

var _ = ginkgo.Describe("Authenticated public APIs", ginkgo.Ordered, func() {
	var datastore *rest.Config
	var key *ecdsa.PrivateKey
	var tenant, operator *httptest.Server
	var configs map[string]string

	ginkgo.BeforeAll(func(ctx ginkgo.SpecContext) {
		t := ginkgo.GinkgoT()
		environment := &envtest.Environment{
			CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
			ErrorIfCRDPathMissing: true, UseExistingCluster: new(false),
		}
		var err error
		datastore, err = environment.Start()
		require.NoError(t, err)
		ginkgo.DeferCleanup(environment.Stop)
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		require.NoError(t, err)
		jwks, _ := newTestJWKS(key, nil)
		configs = map[string]string{}
		for _, surface := range []string{tenantSurface, operatorSurface} {
			dir := t.TempDir()
			writeTestConfiguration(dir, surface, "https://issuer.example.com", jwks)
			configs[surface] = dir
			registrations := Tenant().Registrations
			if surface == operatorSurface {
				registrations = Operator().Registrations
			}
			cfg := resource.ClientConfig{Datastore: datastore, Surface: surface}
			authenticator, err := configureAuthorization(ctx, dir, &cfg, registrations)
			require.NoError(t, err)
			server := newAuthorizedServer(registrations, cfg, authenticator)
			if surface == tenantSurface {
				tenant = server
			} else {
				operator = server
			}
		}
	})

	ginkgo.It("enforces tokens and audience separation on the production routes", func(ctx ginkgo.SpecContext) {
		t := ginkgo.GinkgoT()
		for _, tc := range []struct {
			server         *httptest.Server
			path, audience string
			want           int
		}{
			{tenant, "/healthz", "", 200},
			{operator, "/healthz", "", 200},
			{tenant, "/v1/clusters", "", 401},
			{operator, "/v1/machine-images", "", 401},
			{tenant, "/v1/clusters", "nvke.nvidia.com", 200},
			{tenant, "/v1/clusters", "operator.nvke.nvidia.com", 401},
			{operator, "/v1/machine-images", "operator.nvke.nvidia.com", 200},
			{operator, "/v1/machine-images", "nvke.nvidia.com", 401},
		} {
			claims := jwt.MapClaims{"organization": "org-a", "groups": []string{"viewers"}}
			if tc.server == operator {
				claims = jwt.MapClaims{"organization": "operator-org", "groups": []string{"catalog-readers"}}
			}
			token := ""
			if tc.audience != "" {
				token = mintToken(key, tc.audience, claims)
			}
			response, err := sendRequest(ctx, tc.server, fixtureRequest{
				Method: http.MethodGet, Path: tc.path, Headers: http.Header{"Authorization": {"Bearer " + token}},
			}, nil, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, response.StatusCode, "%s %s", tc.path, tc.audience)
		}
	})

	ginkgo.It("applies deployed roles before request validation", func(ctx ginkgo.SpecContext) {
		t := ginkgo.GinkgoT()
		for _, tc := range []struct {
			name, surface string
			tenant        any
			groups        []string
			op            resource.Operation
			catalog       bool
			want          int
		}{
			{name: "viewer reads clusters", tenant: "org-a", groups: []string{"viewers"}, op: resource.OpGet},
			{name: "viewer lists clusters", tenant: "org-a", groups: []string{"viewers"}, op: resource.OpList},
			{name: "viewer cannot create", tenant: "org-a", groups: []string{"viewers"}, op: resource.OpCreate, want: 403},
			{name: "viewer cannot update", tenant: "org-a", groups: []string{"viewers"}, op: resource.OpUpdate, want: 403},
			{name: "viewer cannot delete", tenant: "org-a", groups: []string{"viewers"}, op: resource.OpDelete, want: 403},
			{name: "editor creates", tenant: "org-a", groups: []string{"editors"}, op: resource.OpCreate},
			{name: "editor updates", tenant: "org-a", groups: []string{"editors"}, op: resource.OpUpdate},
			{name: "editor deletes", tenant: "org-a", groups: []string{"editors"}, op: resource.OpDelete},
			{name: "editor inherits catalog reads", tenant: "org-a", groups: []string{"editors"},
				op: resource.OpGet, catalog: true},
			{name: "admin inherits editor", tenant: "org-a", groups: []string{"admins"}, op: resource.OpCreate},
			{name: "no role", tenant: "org-a", op: resource.OpList, want: 403},
			{name: "unknown role", tenant: "org-a", groups: []string{"unknown"}, op: resource.OpList, want: 403},
			{name: "missing tenant", groups: []string{"viewers"}, op: resource.OpList, want: 403},
			{name: "missing tenant on catalog", groups: []string{"viewers"}, op: resource.OpGet, catalog: true, want: 403},
			{name: "multiple tenants", tenant: []string{"org-a", "org-b"}, groups: []string{"viewers"},
				op: resource.OpList, want: 403},
			{name: "invalid namespace", tenant: "ORG_A", groups: []string{"viewers"}, op: resource.OpList, want: 403},
			{name: "invalid namespace on catalog", tenant: "bad\nvalue", groups: []string{"viewers"},
				op: resource.OpList, catalog: true, want: 403},
			{name: "default namespace", tenant: "default", groups: []string{"viewers"}, op: resource.OpList, want: 403},
			{name: "kubernetes namespace", tenant: "kube-system", groups: []string{"viewers"}, op: resource.OpList, want: 403},
			{name: "nvke namespace", tenant: "nvke-system", groups: []string{"viewers"}, op: resource.OpList, want: 403},
			{name: "service namespace", tenant: "management-engine-system", groups: []string{"viewers"},
				op: resource.OpList, want: 403},
			{name: "operator tenant reserved on tenant API", tenant: "operator-org", groups: []string{"admins"},
				op: resource.OpList, want: 403},
			{name: "catalog reader", surface: "operator", tenant: "operator-org",
				groups: []string{"catalog-readers"}, op: resource.OpGet},
			{name: "catalog reader cannot publish", surface: "operator", tenant: "operator-org",
				groups: []string{"catalog-readers"}, op: resource.OpCreate, want: 403},
			{name: "catalog admin publishes", surface: "operator", tenant: "operator-org",
				groups: []string{"catalog-admins"}, op: resource.OpCreate},
			{name: "catalog admin inherits reads", surface: "operator", tenant: "operator-org",
				groups: []string{"catalog-admins"}, op: resource.OpList},
			{name: "operator still needs role", surface: "operator", tenant: "operator-org", op: resource.OpGet, want: 403},
			{name: "catalog admin role cannot bypass operator gate", surface: "operator", tenant: "org-a",
				groups: []string{"catalog-admins"}, op: resource.OpCreate, want: 403},
		} {
			ginkgo.By(tc.name)
			surface := tc.surface
			server, audience, path := tenant, "nvke.nvidia.com", "/v1/clusters"
			if surface == operatorSurface {
				server, audience, path = operator, "operator.nvke.nvidia.com", "/v1/cluster-releases"
			} else if tc.catalog {
				path = "/v1/control-plane-classes"
			}
			method, body, want := http.MethodGet, "", http.StatusOK
			switch tc.op {
			case resource.OpGet:
				path += "/example"
				want = http.StatusNotFound
			case resource.OpCreate:
				method, body, want = http.MethodPost, "{", http.StatusBadRequest
			case resource.OpUpdate:
				method, body, want = http.MethodPut, "{", http.StatusBadRequest
				path += "/example"
			case resource.OpDelete:
				method, want = http.MethodDelete, http.StatusBadRequest
				path += "/example"
			}
			if tc.want != 0 {
				want = tc.want
			}
			headers := http.Header{
				"Authorization": {"Bearer " + mintToken(key, audience,
					jwt.MapClaims{"organization": tc.tenant, "groups": tc.groups})},
				"Content-Type": {"application/json"}, "If-Match": {"invalid"},
			}
			response, requestErr := sendRequest(ctx, server, fixtureRequest{
				Method: method, Path: path, Headers: headers, Body: json.RawMessage(body),
			}, nil, nil)
			require.NoError(t, requestErr)
			require.Equal(t, want, response.StatusCode, "%s: %#v", tc.name, response.Body)
		}
	})

	ginkgo.It("wraps every mounted operation and retains surface route exclusions", func(ctx ginkgo.SpecContext) {
		t := ginkgo.GinkgoT()
		paths := map[string]string{
			"NVKECluster": "/v1/clusters", "ClusterRelease": "/v1/cluster-releases", "MachineImage": "/v1/machine-images",
			"ControlPlaneClass": "/v1/control-plane-classes", "ClusterReleaseChannel": "/v1/cluster-release-channels",
			"NodeProfile": "/v1/node-profiles", "NodePoolRelease": "/v1/node-pool-releases",
		}
		for _, tc := range []struct {
			name          string
			registrations []resource.Registration
		}{
			{tenantSurface, Tenant().Registrations}, {operatorSurface, Operator().Registrations},
			{"custom", []resource.Registration{ClusterRelease(resource.OpGet, resource.OpList)}},
			{"empty", []resource.Registration{ClusterRelease()}},
		} {
			cfg := resource.ClientConfig{Datastore: datastore, Surface: operatorSurface}
			dir := configs[operatorSurface]
			authenticator, err := configureAuthorization(ctx, dir, &cfg, Operator().Registrations)
			require.NoError(t, err)
			cfg.Namespace = tenantNamespace
			cfg.WrapOperation = func(_ resource.ResourceInfo, _ resource.Operation, _ http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
			}
			server := newAuthorizedServer(tc.registrations, cfg, authenticator)
			token := mintToken(key, "operator.nvke.nvidia.com", nil)
			enabled := map[string][]resource.Operation{}
			for _, registration := range tc.registrations {
				enabled[registration.Info.GVK.Kind] = registration.Info.Verbs
			}
			for kind, path := range paths {
				for _, route := range []struct {
					method, suffix string
					op             resource.Operation
				}{
					{http.MethodPost, "", resource.OpCreate},
					{http.MethodGet, "", resource.OpList},
					{http.MethodGet, "/example", resource.OpGet},
					{http.MethodPut, "/example", resource.OpUpdate},
					{http.MethodDelete, "/example", resource.OpDelete},
				} {
					response, err := sendRequest(ctx, server, fixtureRequest{
						Method: route.method, Path: path + route.suffix, Headers: http.Header{"Authorization": {"Bearer " + token}},
					}, nil, nil)
					require.NoError(t, err)
					if slices.Contains(enabled[kind], route.op) {
						require.Equal(t, http.StatusForbidden, response.StatusCode, "%s: %s %s", tc.name, route.method, path)
					} else {
						require.Contains(t, []int{http.StatusNotFound, http.StatusMethodNotAllowed}, response.StatusCode,
							"%s: %s %s", tc.name, route.method, path)
					}
				}
			}
		}
	})

	ginkgo.It("fails closed on incomplete configuration and missing caller identity", func(ctx ginkgo.SpecContext) {
		t := ginkgo.GinkgoT()
		for _, tc := range []struct{ name, dir, want string }{
			{"missing configuration", "", "--auth-dir is required"},
			{"missing authentication file", t.TempDir(), "loading authentication config"},
		} {
			for _, surface := range []string{tenantSurface, operatorSurface} {
				ginkgo.By(surface + "/" + tc.name)
				cfg := resource.ClientConfig{Surface: surface}
				authenticator, err := configureAuthorization(ctx, tc.dir, &cfg, nil)
				require.ErrorContains(t, err, tc.want)
				require.Nil(t, authenticator)
				require.Nil(t, cfg.WrapOperation)
			}
		}
		ginkgo.By("missing bundle")
		cfg := resource.ClientConfig{Surface: tenantSurface}
		dir := t.TempDir()
		data, err := os.ReadFile(filepath.Join(configs[tenantSurface], "authentication.yaml"))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "authentication.yaml"), data, 0o600))
		authenticator, err := configureAuthorization(ctx, dir, &cfg, Tenant().Registrations)
		require.Error(t, err)
		require.Nil(t, authenticator)
		require.Nil(t, cfg.WrapOperation)
		ginkgo.By("missing authenticated principal")
		authorizer, err := newAuthorization(tenantSurface, configs[tenantSurface], []string{"issuer"}, Tenant().Registrations)
		require.NoError(t, err)
		_, err = authorizer.authorize(ctx, Tenant().Registrations[0].Info, resource.OpList, "")
		var problem *resource.Error
		require.ErrorAs(t, err, &problem)
		require.Equal(t, http.StatusUnauthorized, problem.Status)
	})

	ginkgo.It("pins projected authentication and permissions to one generation", func(ctx ginkgo.SpecContext) {
		t := ginkgo.GinkgoT()
		for _, tc := range []struct {
			name      string
			rotate    bool
			removeOld bool
			want      int
			wantError bool
		}{
			{name: "old generation denies writer", want: http.StatusForbidden},
			{name: "update during JWKS fetch keeps old permissions", rotate: true, want: http.StatusForbidden},
			{name: "removed generation fails startup", rotate: true, removeOld: true, wantError: true},
		} {
			ginkgo.By(tc.name)
			dir := t.TempDir()
			server, fetchResult := newTestJWKS(key, func() error {
				if !tc.rotate {
					return nil
				}
				if err := os.Symlink("new", filepath.Join(dir, "..next")); err != nil {
					return err
				}
				if err := os.Rename(filepath.Join(dir, "..next"), filepath.Join(dir, "..data")); err != nil {
					return err
				}
				if tc.removeOld {
					return os.RemoveAll(filepath.Join(dir, "old"))
				}
				return nil
			})
			for _, generation := range []string{"old", "new"} {
				generationDir := filepath.Join(dir, generation)
				require.NoError(t, os.Mkdir(generationDir, 0o700))
				writeTestConfiguration(generationDir, tenantSurface, "https://"+generation+".example.invalid", server)
				if generation == "old" {
					path := filepath.Join(generationDir, "authorization.yaml")
					data, err := os.ReadFile(path)
					require.NoError(t, err)
					data = []byte(strings.ReplaceAll(string(data), "grants: [cluster-editor]", "grants: [cluster-viewer]"))
					require.NoError(t, os.WriteFile(path, data, 0o600))
				}
			}
			require.NoError(t, os.Symlink("old", filepath.Join(dir, "..data")))
			for _, name := range []string{"authentication.yaml", "authorization.yaml", "roles.json", "policies.cedar"} {
				require.NoError(t, os.Symlink(filepath.Join("..data", name), filepath.Join(dir, name)))
			}
			cfg := resource.ClientConfig{Datastore: datastore, Surface: tenantSurface}
			authenticator, err := configureAuthorization(ctx, dir, &cfg, Tenant().Registrations)
			select {
			case updateErr := <-fetchResult:
				require.NoError(t, updateErr)
			default:
				t.Fatal("expected initial JWKS fetch")
			}
			if tc.wantError {
				require.Error(t, err)
				require.Nil(t, authenticator)
				require.Nil(t, cfg.WrapOperation)
				continue
			}
			require.NoError(t, err)
			api := newAuthorizedServer(Tenant().Registrations, cfg, authenticator)
			signed := mintToken(key, "nvke.nvidia.com", jwt.MapClaims{
				"iss": "https://old.example.invalid", "organization": "org-a", "groups": []string{"editors"},
			})
			response, err := sendRequest(ctx, api, fixtureRequest{
				Method: http.MethodPost, Path: "/v1/clusters", Body: json.RawMessage("{"),
				Headers: http.Header{"Authorization": {"Bearer " + signed}, "Content-Type": {"application/json"}},
			}, nil, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, response.StatusCode, "%s: %#v", tc.name, response.Body)
		}
	})
})

// newAuthorizedServer exercises the production route, probe and middleware construction.
func newAuthorizedServer(
	registrations []resource.Registration,
	cfg resource.ClientConfig,
	authenticator *authn.Authenticator,
) *httptest.Server {
	handler, err := newHandler(registrations, cfg, authenticator)
	require.NoError(ginkgo.GinkgoT(), err)
	server := httptest.NewServer(handler)
	ginkgo.DeferCleanup(server.Close)
	server.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return server
}

// newTestJWKS serves generated public keys and records an optional projection change during key fetching.
func newTestJWKS(key *ecdsa.PrivateKey, onFetch func() error) (*httptest.Server, <-chan error) {
	data, err := json.Marshal(map[string]any{"keys": []any{map[string]any{
		"kty": "EC", "crv": "P-256", "kid": "test", "alg": "ES256", "use": "sig",
		"x": base64.RawURLEncoding.EncodeToString(key.X.FillBytes(make([]byte, 32))),
		"y": base64.RawURLEncoding.EncodeToString(key.Y.FillBytes(make([]byte, 32))),
	}}})
	require.NoError(ginkgo.GinkgoT(), err)
	fetched := make(chan error, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if onFetch != nil {
			fetched <- onFetch()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}))
	ginkgo.DeferCleanup(server.Close)
	return server, fetched
}

// writeTestConfiguration pairs the deployed policy bundle with a local issuer independent of role claims.
func writeTestConfiguration(dir, surface, issuer string, jwks *httptest.Server) {
	t := ginkgo.GinkgoT()
	audience := "nvke.nvidia.com"
	if surface == operatorSurface {
		audience = "operator.nvke.nvidia.com"
	}
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: jwks.Certificate().Raw}))
	config := authn.Config{
		APIVersion: authn.ConfigAPIVersion, Kind: authn.ConfigKind, Audiences: []string{audience},
		Issuers: []authn.Issuer{{
			Name: "issuer", Issuer: issuer, Algorithms: []string{"ES256"},
			JWKS:  &authn.JWKSKeys{URI: jwks.URL, CABundle: ca},
			Admit: &authn.Admit{Claims: []authn.ClaimRule{{Name: "sub", Value: "alice"}}},
		}},
	}
	data, err := json.Marshal(config)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "authentication.yaml"), data, 0o600))
	for _, name := range []string{"authorization.yaml", "roles.json", "policies.cedar"} {
		data, err := os.ReadFile(filepath.Join("..", "..", "config", "auth", surface, name))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), data, 0o600))
	}
}

// mintToken signs a short-lived synthetic token with optional identity claims.
func mintToken(key *ecdsa.PrivateKey, audience string, overrides jwt.MapClaims) string {
	claims := jwt.MapClaims{
		"iss": "https://issuer.example.com", "aud": []string{audience}, "sub": "alice",
		"exp": time.Now().Add(time.Hour).Unix(),
	}
	maps.Copy(claims, overrides)
	token := jwt.NewWithClaims(jwt.SigningMethodES256, claims)
	token.Header["kid"] = "test"
	signed, err := token.SignedString(key)
	require.NoError(ginkgo.GinkgoT(), err)
	return signed
}
