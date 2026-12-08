// SPDX-License-Identifier: Apache-2.0

// This file documents registered HTTP operations and their transport constraints.

package publicapi

import (
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"

	v1 "github.com/dsx-ai-factory/nvke/management-engine/apis/v1"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

const (
	jsonMediaType = "application/json"
	nameProperty  = "name"
)

const conventions = `Resource requests use JSON. Unknown fields, duplicate JSON keys,
and unsupported or repeated query parameters are rejected.

GET routes also accept HEAD, which returns the same headers without a response body.

Authentication depends on the deployment's auth configuration.
When enabled in enforcing mode, callers need a valid bearer token admitted by that configuration.
Tenant and operator servers expose separate routes and may require different token audiences.
Access is granted per caller and scope, not per individual resource.

Item routes accept a resource name or canonical lowercase UUID.
Tenant resources are scoped to the caller's tenant.
Catalog resources are shared across tenants. A UID does not change either scope.
A UUID is always treated as a UID, never as a name.
Resource names cannot use canonical lowercase UUID syntax.

Create, get, and update responses for writable resources include an ETag.
Send it unchanged in If-Match when updating or deleting:
a missing header returns 428 and a stale value returns 412.

PUT replaces the resource configuration managed by this API.
Omitted fields owned exclusively by this API are removed or reset to defaults.
DELETE returns 202 when deletion is requested. Cleanup may continue afterward.

Resource errors use application/problem+json with a stable code and optional field details.
Authentication failures use application/json with a message field.
Descriptions document additional server-enforced constraints, including immutability and cross-field rules.
Passing OpenAPI schema validation does not guarantee that the server will accept a request.

Null is accepted only for fields documented as nullable.
Defaulted fields accept null and use their default value.
Omit other optional fields instead of sending null.`

var errorDescriptions = map[int]string{
	400: "The request is malformed: invalid JSON, an unknown or read-only field, or an unsupported query parameter.",
	401: "Authentication is missing or invalid.",
	403: "The caller is not permitted to perform this operation.",
	404: "The resource was not found.",
	408: "The request body was not received in time.",
	409: "The resource already exists, or the write conflicts with fields another writer owns.",
	410: "The page key has expired. Start the list again without it.",
	412: "The resource has changed since the version supplied in If-Match.",
	413: "The request body exceeds the size limit.",
	415: "The request body is not application/json.",
	422: "The desired state fails validation. May include diagnostics identifying invalid public fields.",
	428: "The If-Match header is missing.",
	500: "The request could not be completed.",
	503: "The datastore could not complete the request, a UID lookup could not finish within its scan limit, " +
		"or a catalog source collection exceeds its read limit.",
}

func document(
	surface Surface,
	naming resource.Naming,
	builder *schemaBuilder,
	published *strings.Replacer,
) (*openapi3.T, error) {
	spec := &openapi3.T{
		OpenAPI: "3.0.3",
		Info: &openapi3.Info{
			Title: "Cluster Service " + surface.Name + " API", Version: "v1",
			Description: "Public " + surface.Name + " operations using " + naming.String() + " HTTP naming.\n\n" +
				conventions + fmt.Sprintf(
				"\n\nRequest bodies are limited to %d bytes and requests have a %s deadline.\n"+
					"Cancellation is cooperative. A deadline does not guarantee a timeout response.\n"+
					"Resource responses use Cache-Control: no-store.",
				resource.DefaultMaxBodyBytes, resource.MaxRequestTimeout),
		},
		Servers:    openapi3.Servers{{URL: "/", Description: "The host serving this API."}},
		Paths:      openapi3.NewPaths(),
		Components: &openapi3.Components{Schemas: openapi3.Schemas{}, Responses: openapi3.ResponseBodies{}},
	}
	spec.Components.SecuritySchemes = openapi3.SecuritySchemes{
		"bearerAuth": {Value: &openapi3.SecurityScheme{
			Type: "http", Scheme: "bearer", BearerFormat: "JWT",
			Description: "Required when the deployment enables enforcing authentication. Use the audience for this API.",
		}},
	}
	problem, err := builder.schema(reflect.TypeFor[resource.Error]())
	if err != nil {
		return nil, err
	}
	problem.Value.Description = "A request failure: its HTTP status, a stable code and the fields at fault."
	problem.Value.Properties["code"].Value.Enum = codeEnum(resource.ProblemCodes(), naming)
	details := problem.Value.Properties["errors"].Value.Items.Value
	details.Properties["code"].Value.Enum = codeEnum(resource.FieldErrorCodes(), naming)
	spec.Components.Schemas["Problem"] = problem
	spec.Components.Responses["Problem"] = problemResponse(
		"Request failure with HTTP status, stable error code and public field diagnostics.")
	for _, registration := range surface.Registrations {
		description := registration.Describe()
		if len(description.Routes) == 0 {
			continue
		}
		name := publicName(description)
		if err := resourceSchemas(spec, builder, description, name); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		spec.Tags = append(spec.Tags, &openapi3.Tag{Name: name, Description: "Operations for " + name + " resources."})
		for _, route := range description.Routes {
			if description.ReadOnly && route.Operation != resource.OpGet && route.Operation != resource.OpList {
				return nil, fmt.Errorf("read-only resource %s has %s", name, route.Operation)
			}
			path := spec.Paths.Value(route.Path)
			if path == nil {
				path = &openapi3.PathItem{}
				spec.Paths.Set(route.Path, path)
			}
			if path.GetOperation(route.Method) != nil {
				return nil, fmt.Errorf("duplicate route %s %s", route.Method, route.Path)
			}
			operationSpec, err := operation(description, route, name, naming)
			if err != nil {
				return nil, fmt.Errorf("%s %s: %w", route.Method, route.Path, err)
			}
			path.SetOperation(route.Method, operationSpec)
			for _, code := range errorStatuses(route.Operation) {
				spec.Components.Responses[strconv.Itoa(code)] = problemResponse(errorDescriptions[code])
			}
		}
	}
	healthOperations(spec)
	authError := openapi3.NewObjectSchema().WithProperty("message", openapi3.NewStringSchema()).
		WithRequired([]string{"message"}).WithoutAdditionalProperties()
	authError.Description = "An authentication or authorization error."
	authError.Properties["message"].Value.Description = "A human-readable explanation of the error."
	for _, status := range []string{"401", "403", "500"} {
		if response := spec.Components.Responses[status]; response != nil {
			spec.Components.Schemas["GenericError"] = &openapi3.SchemaRef{Value: authError}
			response.Value.Content[jsonMediaType] = &openapi3.MediaType{Schema: schemaRef("GenericError")}
			if status == "401" {
				header := &openapi3.Header{}
				header.Description = "Bearer challenge returned when request authentication fails."
				header.Schema = &openapi3.SchemaRef{Value: openapi3.NewStringSchema()}
				header.Example = "Bearer"
				header.Required = true
				response.Value.Headers = openapi3.Headers{"WWW-Authenticate": {Value: header}}
			}
		}
	}
	return spec, nameSchemas(spec, naming, published)
}

func codeEnum(codes []string, naming resource.Naming) []any {
	values := make([]any, len(codes))
	for i, code := range codes {
		values[i] = naming.FieldName(code)
	}
	return values
}

// healthOperations describes the probes served beside every surface's resources.
func healthOperations(spec *openapi3.T) {
	const tag = "Health"
	spec.Tags = append(spec.Tags, &openapi3.Tag{
		Name:        tag,
		Description: "Probes for the process that serves this API. They are not resources and take no parameters.",
	})
	liveness := &openapi3.Operation{
		OperationID: "checkLiveness", Summary: "Check liveness", Tags: []string{tag},
		Security:    &openapi3.SecurityRequirements{},
		Description: "Reports that the process is serving requests.",
		Responses: openapi3.NewResponses(openapi3.WithStatus(http.StatusOK,
			&openapi3.ResponseRef{Value: openapi3.NewResponse().WithDescription("The process is serving.")})),
	}
	readiness := &openapi3.Operation{
		OperationID: "checkReadiness", Summary: "Check readiness", Tags: []string{tag},
		Security:    &openapi3.SecurityRequirements{},
		Description: "Reports whether the service is ready to handle requests.",
		Responses: openapi3.NewResponses(openapi3.WithStatus(http.StatusOK,
			&openapi3.ResponseRef{Value: openapi3.NewResponse().WithDescription("The service is ready.")})),
	}
	readiness.Responses.Set(strconv.Itoa(http.StatusServiceUnavailable), &openapi3.ResponseRef{
		Value: openapi3.NewResponse().WithDescription("The service is not ready.").
			WithContent(openapi3.NewContentWithSchema(openapi3.NewStringSchema(), []string{"text/plain"})),
	})
	spec.Paths.Set(livenessPath, &openapi3.PathItem{Get: liveness})
	spec.Paths.Set(readinessPath, &openapi3.PathItem{Get: readiness})
}

// resourceSchemas shares the spec between response and write envelopes, keeping read-only fields out of requests.
func resourceSchemas(spec *openapi3.T, builder *schemaBuilder, description resource.Description, name string) error {
	if spec.Components.Schemas["ResourceName"] == nil {
		nameSchema, err := builder.schema(reflect.TypeFor[v1.ResourceName]())
		if err != nil {
			return err
		}
		nameSchema.Value.Description = "Immutable client-selected DNS-subdomain name."
		// Canonical UIDs also satisfy the DNS syntax, but are reserved for lookup rather than resource names.
		identifierSchema := *nameSchema.Value
		identifierSchema.Description = "Resource name or canonical lowercase UUID."
		spec.Components.Schemas["ResourceIdentifier"] = &openapi3.SchemaRef{Value: &identifierSchema}
		nameSchema.Value.Not = &openapi3.SchemaRef{Value: openapi3.NewStringSchema().WithPattern(resource.UIDPattern)}
		nameSchema.Value.Description += " Canonical lowercase UUIDs are reserved for UID lookup."
		spec.Components.Schemas["ResourceName"] = nameSchema
	}
	responseSchema, err := builder.schema(description.PublicType)
	if err != nil {
		return err
	}
	responseSchema.Value.Description = "The public representation of a " + name + " resource."
	responseMetadata := responseSchema.Value.Properties["metadata"].Value
	responseMetadata.Description = "The resource's identity and server-assigned metadata."
	responseMetadata.Properties[nameProperty] = schemaRef("ResourceName")
	responseMetadata.Required = []string{nameProperty}
	metadataDescriptions := map[string]string{
		"creationTimestamp": "When the resource was created.",
		"deletionTimestamp": "When deletion was requested. Present until cleanup finishes.",
		"uid":               "Server-assigned identifier accepted in item URLs. Changes when a resource is recreated.",
	}
	for field, schema := range responseMetadata.Properties {
		if field != nameProperty {
			schema.Value.ReadOnly = true
			schema.Value.Description = metadataDescriptions[field]
		}
	}
	for _, field := range []string{"spec", "status"} {
		if schema := responseSchema.Value.Properties[field]; schema != nil {
			component := name + strings.ToUpper(field[:1]) + field[1:]
			if field == "status" {
				schema.Value.ReadOnly = true
			} else if !description.ReadOnly {
				allowDefaultedNulls(schema.Value)
			}
			if schema.Value.Description == "" {
				// A catalog view composes its spec from several sources, so no single source describes it.
				schema.Value.Description = "The fields of a " + name + " that the catalog publishes."
			}
			spec.Components.Schemas[component] = schema
			responseSchema.Value.Properties[field] = schemaRef(component)
		}
	}
	spec.Components.Schemas[name] = responseSchema
	listSchema, err := builder.schema(reflect.TypeFor[resource.List[struct{}]]())
	if err != nil {
		return err
	}
	listSchema.Value.Properties["items"].Value.Items = schemaRef(name)
	listSchema.Value.Properties["items"].Value.WithMaxItems(resource.MaxPageSize)
	listSchema.Value.Description = "One page of " + name + " resources."
	spec.Components.Schemas[name+"List"] = listSchema
	if !description.ReadOnly {
		for _, action := range []string{"Create", "Update"} {
			requestMetadata := openapi3.NewObjectSchema().WithPropertyRef(nameProperty, schemaRef("ResourceName")).
				WithRequired([]string{nameProperty}).WithoutAdditionalProperties()
			requestMetadata.Description = "The name of the resource to " + strings.ToLower(action) + "."
			if responseMetadata.Properties["uid"] != nil {
				uid := openapi3.NewStringSchema().WithNullable()
				uid.Description = "Omit or leave empty. A nonempty UID on create is rejected."
				if action == "Update" {
					uid.Description = "Optional identity check. A nonempty UID must match the current resource."
				} else {
					uid.WithMaxLength(0)
				}
				requestMetadata.WithProperty("uid", uid)
			}
			metadataName := name + action + "Metadata"
			spec.Components.Schemas[metadataName] = &openapi3.SchemaRef{Value: requestMetadata}
			requestSchema := openapi3.NewObjectSchema().WithPropertyRef("metadata", schemaRef(metadataName)).
				WithPropertyRef("spec", schemaRef(name+"Spec")).
				WithRequired([]string{"metadata", "spec"}).WithoutAdditionalProperties()
			requestSchema.Description = "The body of a request to " + strings.ToLower(action) + " a " + name + " resource."
			spec.Components.Schemas[name+action] = &openapi3.SchemaRef{Value: requestSchema}
		}
	}
	return nil
}

func operation(
	description resource.Description,
	route resource.Route,
	name string,
	naming resource.Naming,
) (*openapi3.Operation, error) {
	verb := string(route.Operation)
	operationSpec := &openapi3.Operation{
		OperationID: verb + name, Summary: strings.ToUpper(verb[:1]) + verb[1:] + " " + name,
		Tags: []string{name}, Responses: openapi3.NewResponses(),
	}
	operationSpec.Responses.Set("default", &openapi3.ResponseRef{Ref: "#/components/responses/Problem"})
	for _, code := range errorStatuses(route.Operation) {
		status := strconv.Itoa(code)
		operationSpec.Responses.Set(status, &openapi3.ResponseRef{Ref: "#/components/responses/" + status})
	}
	if strings.HasSuffix(route.Path, "/{identifier}") {
		parameter := openapi3.NewPathParameter("identifier")
		parameter.Schema = schemaRef("ResourceIdentifier")
		parameter.Description = fmt.Sprintf("The resource name or canonical lowercase UUID. "+
			"UID lookup scans at most %d resources within the same scope. An incomplete lookup returns 503.",
			resource.MaxUIDLookupItems)
		operationSpec.Parameters = append(operationSpec.Parameters, &openapi3.ParameterRef{Value: parameter})
	}
	selectableFields := make([]string, len(description.Fields))
	for i, field := range description.Fields {
		var err error
		selectableFields[i], err = naming.FieldPath(description.PublicType, field)
		if err != nil {
			return nil, err
		}
	}
	for _, name := range route.Query {
		parameter, err := queryParameter(name, selectableFields, naming)
		if err != nil {
			return nil, err
		}
		operationSpec.Parameters = append(operationSpec.Parameters, parameter)
	}
	status, body := http.StatusOK, schemaRef(name)
	result := "The requested resource."
	switch route.Operation {
	case resource.OpCreate:
		status = http.StatusCreated
		operationSpec.Description = "Creates the resource identified by metadata.name. " +
			"Omitted optional fields use their documented defaults."
		operationSpec.RequestBody = requestBody(name + "Create")
		result = "The created resource."
	case resource.OpGet:
		operationSpec.Description = "Returns the resource identified by name or UID."
		if description.ReadOnly {
			operationSpec.Description += " Hidden catalog entries remain accessible by name or UID. " +
				"An entry without an eligible public view returns 404 even if its backing resource exists."
		}
	case resource.OpUpdate:
		operationSpec.Summary = "Replace " + name
		operationSpec.Description = "Replaces the resource configuration managed by this API. " +
			"Omitted fields owned exclusively by this API are removed or reset to defaults. " +
			"The body name must match the resolved resource's name, including when the URL uses its UID."
		operationSpec.RequestBody = requestBody(name + "Update")
		result = "The resource after applying the desired state."
	case resource.OpList:
		operationSpec.OperationID = verb + plural(name)
		body = schemaRef(name + "List")
		operationSpec.Summary += " resources"
		operationSpec.Description = fmt.Sprintf("Returns one page of resources. "+
			"Read the next page with the returned %s while %s is true.",
			naming.FieldName("pageKey"), naming.FieldName("hasMore"))
		if description.ReadOnly {
			operationSpec.Description += " Hidden entries are excluded. " +
				"Eligible views are filtered and sorted by name before pagination. " +
				"Changes to these results invalidate the page key."
		}
		result = "One page of resources."
	case resource.OpDelete:
		status, body = http.StatusAccepted, nil
		operationSpec.Description = "Requests deletion without waiting for cleanup of the resource and its dependents."
		result = "Deletion was requested."
	}
	if description.ReadOnly {
		operationSpec.Description += fmt.Sprintf(" Any source or dependency collection scanned to build this view "+
			"is limited to %d items before filtering. Exceeding the limit returns 503.", resource.MaxCatalogSourceItems)
	}
	if route.Operation == resource.OpUpdate || route.Operation == resource.OpDelete {
		// A quoted version with at least one character that is not a zero. Request validators cannot
		// decode a parameter whose schema excludes the all-zero versions with "not".
		etag := openapi3.NewStringSchema().WithMinLength(3).
			WithPattern(`^"[^" ,*\t\r\n]*[^" ,*\t\r\n0][^" ,*\t\r\n]*"$`)
		parameter := openapi3.NewHeaderParameter("If-Match").
			WithRequired(true).WithSchema(etag).
			WithDescription("Send exactly one prior ETag including quotes. " +
				"Wildcards, weak ETags, and all-zero versions are rejected.")
		operationSpec.Parameters = append(operationSpec.Parameters, &openapi3.ParameterRef{Value: parameter})
	}
	response := openapi3.NewResponse().WithDescription(result)
	if body != nil {
		response.WithJSONSchemaRef(body)
	}
	if !description.ReadOnly && route.Operation != resource.OpList && route.Operation != resource.OpDelete {
		header := &openapi3.Header{}
		header.Description = "Quoted resource version. Send it unchanged in If-Match for update or delete."
		header.Schema = &openapi3.SchemaRef{Value: openapi3.NewStringSchema()}
		response.Headers = openapi3.Headers{"ETag": {Value: header}}
	}
	operationSpec.Responses.Set(strconv.Itoa(status), &openapi3.ResponseRef{Value: response})
	return operationSpec, nil
}

func errorStatuses(operationKind resource.Operation) []int {
	common := []int{400, 401, 403, 500, 503}
	switch operationKind {
	case resource.OpCreate:
		return append(common, 408, 409, 413, 415, 422)
	case resource.OpGet:
		return append(common, 404)
	case resource.OpList:
		return append(common, 410)
	case resource.OpUpdate:
		return append(common, 404, 408, 409, 412, 413, 415, 422, 428)
	case resource.OpDelete:
		return append(common, 404, 412, 428)
	default:
		return common
	}
}

func schemaRef(name string) *openapi3.SchemaRef {
	return &openapi3.SchemaRef{Ref: "#/components/schemas/" + name}
}

func requestBody(name string) *openapi3.RequestBodyRef {
	body := openapi3.NewRequestBody().WithRequired(true).WithJSONSchemaRef(schemaRef(name))
	body.Description = "The resource identity and complete desired configuration."
	return &openapi3.RequestBodyRef{Value: body}
}

func problemResponse(description string) *openapi3.ResponseRef {
	return &openapi3.ResponseRef{Value: openapi3.NewResponse().WithDescription(description).
		WithContent(openapi3.NewContentWithSchemaRef(schemaRef("Problem"), []string{"application/problem+json"}))}
}

func queryParameter(name string, selectableFields []string, naming resource.Naming) (*openapi3.ParameterRef, error) {
	parameter := openapi3.NewQueryParameter(naming.FieldName(name))
	switch name {
	case "pageSize":
		parameter.Description = fmt.Sprintf("Number of results (default %d, maximum %d).",
			resource.DefaultPageSize, resource.MaxPageSize)
		parameter.WithSchema(openapi3.NewIntegerSchema().WithMin(1).WithMax(resource.MaxPageSize).
			WithDefault(resource.DefaultPageSize))
	case "pageKey":
		parameter.Description = fmt.Sprintf("Use the %s returned by the previous list response. Keep the same filters. "+
			"At most %d UTF-8 bytes.",
			naming.FieldName("pageKey"), resource.MaxPageKeyBytes)
		parameter.WithSchema(openapi3.NewStringSchema().WithMaxLength(resource.MaxPageKeyBytes))
		parameter.AllowEmptyValue = true
	case "fieldSelector":
		parameter.Description = fmt.Sprintf("Comma-separated equality filters on: %s. "+
			"Each field may appear once. At most %d UTF-8 bytes.",
			strings.Join(selectableFields, ", "), resource.MaxFieldSelectorBytes)
		parameter.WithSchema(openapi3.NewStringSchema().WithMinLength(1).WithMaxLength(resource.MaxFieldSelectorBytes))
	case "version":
		parameter.Description = "Filter channel versions by major.minor, major.minor.patch, or an exact suffixed version. " +
			"Numeric version components must fit unsigned 64-bit integers."
		parameter.WithSchema(openapi3.NewStringSchema().WithMinLength(1).WithMaxLength(v1.MaxCatalogVersionLength).
			WithPattern(v1.CatalogVersionPattern))
	case "propagationPolicy":
		parameter.Description = "Delete dependent resources after the resource (background) or before it (foreground). " +
			"An omitted or empty value selects background."
		parameter.WithSchema(openapi3.NewStringSchema().WithEnum("background", "foreground", "").WithDefault("background"))
		parameter.AllowEmptyValue = true
	default:
		return nil, fmt.Errorf("undocumented query parameter %q", name)
	}
	return &openapi3.ParameterRef{Value: parameter}, nil
}
