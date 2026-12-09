// SPDX-License-Identifier: Apache-2.0

// These tests check public schema projection, naming and preservation of literal values.

package publicapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/dsx-ai-factory/nvke/auth/authz"
	v1 "github.com/dsx-ai-factory/nvke/management-engine/apis/v1"
	"github.com/dsx-ai-factory/nvke/management-engine/config/crd"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

func loadDocument(t *testing.T, surface Surface, naming resource.Naming) *openapi3.T {
	t.Helper()
	data, err := OpenAPI(crd.Schemas, surface, naming, true)
	require.NoError(t, err)
	doc, err := openapi3.NewLoader().LoadFromData(data)
	require.NoError(t, err)
	return doc
}

func TestPublicSchemas(t *testing.T) {
	tenant := loadDocument(t, Tenant(), resource.SnakeCase)
	operator := loadDocument(t, Operator(), resource.SnakeCase)
	for _, doc := range []*openapi3.T{tenant, operator} {
		name := doc.Components.Schemas["ResourceName"].Value
		require.Equal(t, resource.UIDPattern, name.Not.Value.Pattern)
		require.Nil(t, name.Default)
		require.False(t, name.ReadOnly)
		for _, test := range []struct {
			value     string
			validName bool
		}{
			{"example", true}, {"550e8400-e29b-41d4-a716-446655440000", false},
		} {
			require.Equal(t, test.validName, name.VisitJSON(test.value) == nil, test.value)
			require.NoError(t, doc.Components.Schemas["ResourceIdentifier"].Value.VisitJSON(test.value))
		}
	}
	require.Equal(t, "createCluster", tenant.Paths.Value("/v1/clusters").Post.OperationID)
	cluster := tenant.Components.Schemas["ClusterSpec"].Value
	require.Nil(t, cluster.Properties["control_plane_class"].Value.Not, "references retain their source constraints")
	for _, description := range []string{
		"ClusterSpec configures a cluster's control plane and node pools.",
		"network is required when node_pools are configured", "authentication is only configurable at cluster creation",
	} {
		require.Contains(t, cluster.Description, description)
	}
	pools := cluster.Properties["node_pools"].Value
	require.Contains(t, pools.Description, "unique combinations of these keys: name.")
	taints := pools.Items.Value.Properties["user_params"].Value.Properties["taints"].Value
	require.Contains(t, taints.Description, "unique combinations of these keys: key, effect.")
	require.False(t, taints.UniqueItems, "map keys are not equivalent to whole-item uniqueness")
	jwt := cluster.Properties["authentication"].Value.Properties["jwt"].Value
	require.Contains(t, jwt.Description, "issuer URLs must be unique")
	audiences := jwt.Items.Value.Properties["issuer"].Value.Properties["audiences"].Value
	require.True(t, audiences.UniqueItems)

	nodes := tenant.Paths.Value("/v1/node-profiles").Get
	require.Contains(t, parameter(t, nodes, "field_selector").Description, "spec.profile, spec.tag")
	version := parameter(t, tenant.Paths.Value("/v1/cluster-release-channels").Get, "version").Schema.Value
	require.True(t, version.Type.Is("string"))
	require.Equal(t, v1.CatalogVersionPattern, version.Pattern)
	require.Equal(t, uint64(v1.MaxCatalogVersionLength), *version.MaxLength)
	require.Equal(t, uint64(1), version.MinLength)

	catalog := tenant.Components.Schemas["NodeProfileSpec"].Value
	require.Contains(t, catalog.Properties, "operating_system")
	require.Contains(t, catalog.Properties, "architecture")
	// Fields inlined from a projection keep their source's documentation and limits.
	require.NotEmpty(t, catalog.Properties["architecture"].Value.Description)
	require.NotEmpty(t, catalog.Properties["tag"].Value.Pattern)
	channel := tenant.Components.Schemas["ClusterReleaseChannelSpec"].Value
	require.NotEmpty(t, channel.Properties["versions"].Value.Description)
	require.Empty(t, channel.Properties["versions"].Value.Items.Value.Description)
	require.NotContains(t, catalog.Properties, "machine_image_ref")
	require.NotContains(t, catalog.Properties, "machine_init")
	require.NotContains(t, catalog.Properties["profile"].Value.Description, "profile is immutable")
	lifecycle := catalog.Properties["lifecycle"].Value
	require.NotContains(t, lifecycle.Properties, "hidden")
	require.Contains(t, lifecycle.Required, "deprecated")
	require.Equal(t, "date-time", lifecycle.Properties["supported_until"].Value.Format)
	class := tenant.Components.Schemas["ControlPlaneClassSpec"].Value
	require.NotContains(t, class.Properties, "rollout")
	require.NotContains(t, class.Description, "max_surge")
	replicas := class.Properties["control_plane"].Value.Properties["replicas"].Value
	require.Equal(t, float64(1), *replicas.Min)

	writeSpec := operator.Components.Schemas["ControlPlaneClassSpec"].Value
	require.Contains(t, writeSpec.Required, "rollout")
	require.Contains(t, writeSpec.Properties["control_plane"].Value.Required, "replicas")
	require.NotContains(t, writeSpec.Required, "lifecycle") // +optional overrides the non-omitempty JSON tag.
	require.Contains(t, writeSpec.Description, "single-replica control planes require max_surge 1")
	profile := operator.Components.Schemas["NodeProfileSpec"].Value.Properties["profile"].Value
	require.Contains(t, profile.Description, "profile is immutable")
	require.False(t, profile.ReadOnly, "immutable fields remain writable at creation")
	metadata := operator.Components.Schemas["MachineImage"].Value.Properties["metadata"].Value
	require.Equal(t, "date-time", metadata.Properties["creation_timestamp"].Value.Format)
	for _, field := range []string{"namespace", "resource_version", "managed_fields", "annotations"} {
		require.NotContains(t, metadata.Properties, field)
	}
}

func TestCatalogCollectionProjection(t *testing.T) {
	item := openapi3.NewObjectSchema().WithProperty("name", openapi3.NewStringSchema().WithPattern("^[a-z]+$")).
		WithProperty("private", openapi3.NewStringSchema()).WithRequired([]string{"name", "private"})
	item.Default = map[string]any{"name": "default", "private": "internal"}
	source := openapi3.NewObjectSchema().WithAdditionalProperties(
		openapi3.NewArraySchema().WithItems(item).WithMinItems(1))
	shape := openapi3.NewObjectSchema().WithAdditionalProperties(openapi3.NewArraySchema().WithItems(
		openapi3.NewObjectSchema().WithProperty("name", openapi3.NewStringSchema()).WithRequired([]string{"name"})))
	projected, err := projectSchema(source, shape)
	require.NoError(t, err)
	list := projected.AdditionalProperties.Schema.Value
	require.Equal(t, uint64(1), list.MinItems)
	publicItem := list.Items.Value
	require.Len(t, publicItem.Properties, 1)
	require.Equal(t, []string{"name"}, publicItem.Required)
	require.Equal(t, "^[a-z]+$", publicItem.Properties["name"].Value.Pattern)
	require.Nil(t, publicItem.Default)
	require.Contains(t, item.Properties, "private", "projection must preserve its source")
}

func TestPublicProblemResponses(t *testing.T) {
	for _, surface := range []Surface{Tenant(), Operator()} {
		for _, naming := range []resource.Naming{resource.SnakeCase, resource.CamelCase} {
			t.Run(surface.Name+"/"+naming.String(), func(t *testing.T) {
				doc := loadDocument(t, surface, naming)
				for _, test := range []struct {
					status        int
					failure       error
					authorization bool
					challenge     string
				}{
					{401, resource.Unauthorized(), false, "Bearer"},
					{403, resource.Forbidden(), false, ""}, {500, errors.New("private failure"), false, ""},
					{400, resource.Invalid(resource.FieldError{Code: "invalid", Message: "Invalid field."}), false, ""},
					{403, authz.ErrDenied, true, ""}, {500, errors.New("private authorization failure"), true, ""},
				} {
					response := httptest.NewRecorder()
					contentType := "application/problem+json"
					if test.authorization {
						authz.WriteError(response, httptest.NewRequest(http.MethodGet, "/", nil), test.failure, nil)
						contentType = jsonMediaType
					} else {
						resource.WriteError(response, test.failure, naming)
					}
					require.Equal(t, test.status, response.Code)
					require.Equal(t, test.challenge, response.Header().Get("WWW-Authenticate"))
					var body map[string]any
					require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
					content := doc.Components.Responses[strconv.Itoa(test.status)].Value.Content[contentType]
					require.NotNil(t, content)
					require.NoError(t, content.Schema.Value.VisitJSON(body), response.Body.String())
					require.Equal(t, contentType, response.Header().Get("Content-Type"))
				}
			})
		}
	}
}

func TestSchemaRewritingPreservesContract(t *testing.T) {
	published, err := kindNames([]Surface{Tenant(), Operator()})
	require.NoError(t, err)
	const largeLimit = 1<<54 + 1
	const literalJSON = `{"description":"NVKECluster","nodeIDs":"nodeIDs","nested":[{"description":"NVKEClusterSpec"}]}`
	for _, format := range []struct {
		naming                  resource.Naming
		field, list, dictionary string
	}{
		{resource.SnakeCase, "node_ids", "node_list", "node_map"},
		{resource.CamelCase, "nodeIDs", "nodeList", "nodeMap"},
	} {
		t.Run(format.list, func(t *testing.T) {
			var literal map[string]any
			require.NoError(t, json.Unmarshal([]byte(literalJSON), &literal))
			value := openapi3.NewStringSchema().WithPattern("^NVKECluster/nodeIDs$").WithMaxLength(largeLimit).
				WithEnum("NVKECluster", "nodeIDs", literal)
			value.Default, value.Example = "NVKECluster nodeIDs", "NVKECluster nodeIDs"
			value.Description = "NVKEClusterStatus from the NVKE controller."
			item := openapi3.NewObjectSchema().WithProperty("nodeIDs", value).WithRequired([]string{"nodeIDs"})
			item.Description = "nodeIDs must be present. nodeIDsSuffix is unrelated."
			list := openapi3.NewArraySchema().WithItems(item)
			list.Extensions = map[string]any{"x-kubernetes-list-map-keys": []string{"nodeIDs"}}
			dictionary := openapi3.NewObjectSchema().WithAdditionalProperties(item)
			dictionary.Example = literal
			schema := openapi3.NewObjectSchema().WithProperty("nodeList", list).WithProperty("nodeMap", dictionary)
			schema.Description = "NVKEClusterSpec"
			schema.Default, schema.Example = literal, literal
			schema.Extensions = map[string]any{"x-example": literal}
			for _, name := range []string{"description", "enum", "default", "example", "examples", "value", "x-field"} {
				property := openapi3.NewStringSchema()
				property.Description = "NVKECluster"
				schema.WithProperty(name, property)
			}
			spec := &openapi3.T{
				OpenAPI: "3.0.3", Paths: openapi3.NewPaths(),
				Info: &openapi3.Info{Title: "Operator API", Version: "v1", Description: "Works with NVKECluster resources."},
				Components: &openapi3.Components{
					Schemas: openapi3.Schemas{"NVKECluster": {Value: schema}, "default": {Value: schema}},
					Examples: openapi3.Examples{"default": {Value: &openapi3.Example{
						Description: "NVKECluster", Value: literal,
					}}},
				},
			}
			require.NoError(t, nameSchemas(spec, format.naming, published))
			before, err := json.Marshal(spec)
			require.NoError(t, err)
			data, err := encode(spec)
			require.NoError(t, err)
			var decoded openapi3.T
			require.NoError(t, yaml.Unmarshal(data, &decoded))
			after, err := json.Marshal(spec)
			require.NoError(t, err)
			require.Equal(t, before, after, "encoding must not mutate the document")
			require.Equal(t, "Works with NVKECluster resources.", decoded.Info.Description)
			require.Contains(t, decoded.Components.Schemas, "NVKECluster", "schema identifiers must not be rewritten")
			result := decoded.Components.Schemas["NVKECluster"].Value
			require.Equal(t, "ClusterSpec", result.Description)
			require.Equal(t, "ClusterSpec", decoded.Components.Schemas["default"].Value.Description)
			for _, name := range []string{"description", "enum", "default", "example", "examples", "value", "x-field"} {
				require.Equal(t, "Cluster", result.Properties[format.naming.FieldName(name)].Value.Description, name)
			}
			resultList := result.Properties[format.list].Value
			require.Empty(t, resultList.Extensions)
			require.Contains(t, resultList.Description, "unique combinations of these keys: "+format.field+".")
			resultItem := resultList.Items.Value
			require.Equal(t, []string{format.field}, resultItem.Required)
			require.Equal(t, format.field+" must be present. nodeIDsSuffix is unrelated.", resultItem.Description)
			resultField := resultItem.Properties[format.field].Value
			require.Equal(t, "ClusterStatus from the NVKE controller.", resultField.Description)
			require.Equal(t, "^NVKECluster/nodeIDs$", resultField.Pattern)
			require.Equal(t, uint64(largeLimit), *resultField.MaxLength)
			require.Equal(t, "NVKECluster nodeIDs", resultField.Default)
			require.Equal(t, "NVKECluster nodeIDs", resultField.Example)
			require.Len(t, resultField.Enum, 3)
			require.Equal(t, []any{"NVKECluster", "nodeIDs"}, resultField.Enum[:2])
			resultMap := result.Properties[format.dictionary].Value
			require.Contains(t, resultMap.AdditionalProperties.Schema.Value.Properties, format.field)
			example := decoded.Components.Examples["default"].Value
			require.Equal(t, "NVKECluster", example.Description)
			for _, preserved := range []any{
				result.Default, result.Example, result.Extensions["x-example"],
				resultMap.Example, resultField.Enum[2], example.Value,
			} {
				data, err := json.Marshal(preserved)
				require.NoError(t, err)
				require.JSONEq(t, literalJSON, string(data))
			}
		})
	}
	collision := openapi3.NewObjectSchema().WithProperty("nodeIDs", openapi3.NewStringSchema()).
		WithProperty("node_ids", openapi3.NewStringSchema())
	spec := &openapi3.T{Components: &openapi3.Components{Schemas: openapi3.Schemas{"Collision": {Value: collision}}}}
	require.ErrorContains(t, nameSchemas(spec, resource.SnakeCase, published), "collides")
}

func TestKindNamesUseAllSurfaces(t *testing.T) {
	profile := func(kind string, verbs ...resource.Operation) resource.Registration {
		return resource.NewRegistration[v1.PublicNodeProfile, v1.NodeProfile](
			"/v1/node-profiles", "NodeProfile", resource.ResourceInfo{
				GVK: v1.SchemeGroupVersion.WithKind(kind), Verbs: verbs,
			})
	}
	definitions := []Surface{
		{Name: "tenant", Registrations: []resource.Registration{NVKECluster(resource.OpGet)}},
		{Name: "operator", Registrations: []resource.Registration{
			profile("NVKEClusterProfile", resource.OpGet), profile("NVKECluster"),
			resource.NewReadRegistration[v1.ControlPlaneClass]("/v1/cluster-views", "ControlPlaneClass", resource.ResourceInfo{
				GVK: v1.SchemeGroupVersion.WithKind("NVKEClusterView"), Verbs: []resource.Operation{resource.OpGet},
			}),
		}},
	}
	published, err := kindNames(definitions)
	require.NoError(t, err)
	require.Equal(t, "ClusterSpec, NodeProfileSpec and NVKEClusterViewSpec from the NVKE controller.",
		published.Replace("NVKEClusterSpec, NVKEClusterProfileSpec and NVKEClusterViewSpec from the NVKE controller."))
	definitions[1].Registrations = append(definitions[1].Registrations, profile("NVKECluster", resource.OpGet))
	_, err = kindNames(definitions)
	require.ErrorContains(t, err, "kind NVKECluster is published as both Cluster and NodeProfile")
}

func parameter(t *testing.T, op *openapi3.Operation, name string) *openapi3.Parameter {
	t.Helper()
	parameter := op.Parameters.GetByInAndName(openapi3.ParameterInQuery, name)
	require.NotNil(t, parameter, "missing query parameter %s", name)
	return parameter
}

func TestDisabledRegistrationPublishesNoResourceSchemas(t *testing.T) {
	registrations := []resource.Registration{NVKECluster()}
	builder, err := newSchemaBuilder(os.DirFS(t.TempDir()), registrations)
	require.NoError(t, err)
	surface := Surface{Name: "tenant", Registrations: registrations}
	doc, err := document(surface, resource.SnakeCase, builder, strings.NewReplacer())
	require.NoError(t, err)
	// A surface without resources still serves its health probes.
	require.Equal(t, 2, doc.Paths.Len())
	require.Nil(t, doc.Paths.Value("/v1/clusters"))
	require.Len(t, doc.Components.Schemas, 1)
	require.Contains(t, doc.Components.Schemas, "Problem")
}

func TestUndocumentedQueryFailsGeneration(t *testing.T) {
	_, err := operation(resource.Description{}, resource.Route{
		Operation: resource.OpList, Method: http.MethodGet, Path: "/widgets", Query: []string{"newQuery"},
	}, "Widget", resource.SnakeCase)
	require.ErrorContains(t, err, `undocumented query parameter "newQuery"`)
}

func TestIndependentSurfaceNaming(t *testing.T) {
	published, err := kindNames([]Surface{Tenant(), Operator()})
	require.NoError(t, err)
	for _, naming := range []resource.Naming{resource.SnakeCase, resource.CamelCase} {
		t.Run(naming.String(), func(t *testing.T) {
			field := naming.FieldName
			docs := map[string]*openapi3.T{
				"tenant":   loadDocument(t, Tenant(), naming),
				"operator": loadDocument(t, Operator(), naming),
			}
			for _, surface := range []string{"tenant", "operator"} {
				doc := docs[surface]
				require.Equal(t, "Cluster Service "+surface+" API", doc.Info.Title)
				require.Equal(t, openapi3.SecurityRequirements{{"bearerAuth": {}}}, doc.Security)
				require.Contains(t, doc.Components.SecuritySchemes, "bearerAuth")
				for _, status := range []string{"401", "403", "500"} {
					response := doc.Components.Responses[status].Value
					require.Equal(t, "#/components/schemas/GenericError", response.Content[jsonMediaType].Schema.Ref)
					if status == "401" {
						header := response.Headers["WWW-Authenticate"]
						require.NotNil(t, header)
						require.True(t, header.Value.Schema.Value.Type.Is("string"))
						require.Equal(t, "Bearer", header.Value.Example)
						require.True(t, header.Value.Required)
					} else {
						require.NotContains(t, response.Headers, "WWW-Authenticate")
					}
				}
				require.Contains(t, doc.Info.Description, fmt.Sprintf("limited to %d bytes", resource.DefaultMaxBodyBytes))
				require.Contains(t, doc.Info.Description, resource.MaxRequestTimeout.String()+" deadline")
				class := doc.Components.Schemas["ControlPlaneClassSpec"].Value
				require.Contains(t, class.Properties, field("controlPlane"))
				require.Contains(t, class.Required, field("controlPlane"))
				metadataResource := map[string]string{"tenant": "Cluster", "operator": "MachineImage"}[surface]
				metadata := doc.Components.Schemas[metadataResource].Value.Properties["metadata"].Value
				require.Contains(t, metadata.Properties, field("creationTimestamp"))
				catalogMetadata := doc.Components.Schemas["ControlPlaneClass"].Value.Properties["metadata"].Value
				require.True(t, catalogMetadata.Properties["uid"].Value.ReadOnly)
				list := doc.Components.Schemas["ControlPlaneClassList"].Value
				require.EqualValues(t, resource.MaxPageSize, *list.Properties["items"].Value.MaxItems)
				require.Contains(t, list.Properties, field("pageKey"))
				require.Contains(t, list.Required, field("hasMore"))
				op := doc.Paths.Value("/v1/control-plane-classes").Get
				require.Equal(t, "listControlPlaneClasses", op.OperationID)
				pageSize := parameter(t, op, field("pageSize")).Schema.Value
				require.EqualValues(t, resource.DefaultPageSize, pageSize.Default)
				require.EqualValues(t, resource.MaxPageSize, *pageSize.Max)
				require.EqualValues(t, 1, *pageSize.Min)
				pageKey := parameter(t, op, field("pageKey"))
				require.True(t, pageKey.AllowEmptyValue)
				require.EqualValues(t, resource.MaxPageKeyBytes, *pageKey.Schema.Value.MaxLength)
				require.Contains(t, pageKey.Description, fmt.Sprintf("%d UTF-8 bytes", resource.MaxPageKeyBytes))
				require.Contains(t, pageKey.Description, field("pageKey"))
				require.Contains(t, op.Description, field("hasMore"))
				problem := doc.Components.Schemas["Problem"].Value
				for _, code := range resource.ProblemCodes() {
					require.Contains(t, problem.Properties["code"].Value.Enum, field(code))
				}
				fieldCodes := problem.Properties["errors"].Value.Items.Value.Properties["code"].Value.Enum
				for _, code := range resource.FieldErrorCodes() {
					require.Contains(t, fieldCodes, field(code))
				}
				expected := []string{"GET " + livenessPath, "GET " + readinessPath}
				definition := map[string]Surface{"tenant": Tenant(), "operator": Operator()}[surface]
				for _, registration := range definition.Registrations {
					for _, route := range registration.Describe().Routes {
						expected = append(expected, route.Method+" "+route.Path)
						if strings.HasSuffix(route.Path, "/{identifier}") {
							op := doc.Paths.Value(route.Path).GetOperation(route.Method)
							identifier := op.Parameters.GetByInAndName(openapi3.ParameterInPath, "identifier")
							require.NotNil(t, identifier)
							require.Equal(t, "#/components/schemas/ResourceIdentifier", identifier.Schema.Ref)
							require.NotContains(t, identifier.Description, "scan", "the UID lookup cap stays internal")
							require.NotContains(t, identifier.Description, "503")
						}
					}
				}
				var actual []string
				for path, item := range doc.Paths.Map() {
					for method := range item.Operations() {
						actual = append(actual, method+" "+path)
					}
				}
				require.ElementsMatch(t, expected, actual)
				require.NoError(t, doc.WalkSchemas(func(path string, ref *openapi3.SchemaRef) error {
					for extension := range ref.Value.Extensions {
						require.False(t, strings.HasPrefix(extension, "x-kubernetes-"), "%s%s: %s", surface, path, extension)
					}
					require.NotContains(t, ref.Value.Description, "NVKE", "%s%s", surface, path)
					require.NotContains(t, ref.Value.Description, "NKE", "%s%s", surface, path)
					require.Equal(t, published.Replace(ref.Value.Description), ref.Value.Description, "%s%s", surface, path)
					return nil
				}))
			}
			require.Equal(t, "listClusters", docs["tenant"].Paths.Value("/v1/clusters").Get.OperationID)
			for _, action := range []string{"Create", "Update"} {
				metadata := docs["tenant"].Components.Schemas["Cluster"+action].Value.Properties["metadata"]
				require.Equal(t, "#/components/schemas/Cluster"+action+"Metadata", metadata.Ref)
			}
			cluster := docs["tenant"].Components.Schemas["ClusterSpec"].Value
			require.Contains(t, cluster.Properties, field("nodePools"))
			require.Contains(t, cluster.Properties["network"].Value.Required, field("vpcID"))
			catalog := docs["tenant"].Components.Schemas["NodeProfileSpec"].Value
			require.Contains(t, catalog.Properties, field("operatingSystem"))
			selector := parameter(t, docs["tenant"].Paths.Value("/v1/node-profiles").Get, field("fieldSelector"))
			require.EqualValues(t, resource.MaxFieldSelectorBytes, *selector.Schema.Value.MaxLength)
			require.Contains(t, selector.Description, fmt.Sprintf("%d UTF-8 bytes", resource.MaxFieldSelectorBytes))
			policy := parameter(t, docs["operator"].Paths.Value("/v1/control-plane-classes/{identifier}").Delete,
				field("propagationPolicy"))
			require.True(t, policy.AllowEmptyValue)
			require.Equal(t, "background", policy.Schema.Value.Default)
		})
	}
}

func TestPublishedContracts(t *testing.T) {
	for _, surface := range []Surface{Tenant(), Operator()} {
		t.Run(surface.Name, func(t *testing.T) {
			committed, err := os.ReadFile("../../openapi/" + surface.Name + ".openapi.yaml")
			require.NoError(t, err)
			matches := 0
			for _, naming := range []resource.Naming{resource.SnakeCase, resource.CamelCase} {
				generated, err := OpenAPI(crd.Schemas, surface, naming, true)
				require.NoError(t, err)
				if bytes.Equal(committed, generated) {
					matches++
				}
			}
			require.Equal(t, 1, matches, "the published contract must match exactly one naming format")
		})
	}
}

func TestSelectorNames(t *testing.T) {
	for _, test := range []struct {
		naming       resource.Naming
		query, field string
	}{
		{resource.SnakeCase, "field_selector", "spec.network.vpc_id"},
		{resource.CamelCase, "fieldSelector", "spec.network.vpcID"},
	} {
		op, err := operation(resource.Description{
			PublicType: reflect.TypeFor[v1.Cluster](), Fields: []string{"spec.network.vpcID"},
		}, resource.Route{Operation: resource.OpList, Query: []string{"fieldSelector"}}, "Cluster", test.naming)
		require.NoError(t, err)
		require.Contains(t, parameter(t, op, test.query).Description, test.field)
	}
}
