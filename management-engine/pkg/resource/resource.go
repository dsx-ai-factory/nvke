// SPDX-License-Identifier: Apache-2.0

// Package resource serves typed read and CRUDL APIs backed by Kubernetes custom resources.
// Hosts select resources, configure HTTP naming and limits, and supply datastore access,
// trusted namespace resolution, authentication and authorization.
package resource

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

// Operation identifies a public operation, independently of datastore verbs.
type Operation string

// Supported public operations.
const (
	OpCreate Operation = "create"
	OpGet    Operation = "get"
	OpList   Operation = "list"
	OpUpdate Operation = "update"
	OpDelete Operation = "delete"
)

// AllOps returns every public operation: create, get, list, update, and delete.
func AllOps() []Operation {
	return []Operation{OpCreate, OpGet, OpList, OpUpdate, OpDelete}
}

// ReadOps returns the get and list operations.
func ReadOps() []Operation {
	return []Operation{OpGet, OpList}
}

// Scope specifies the datastore scope of a resource.
type Scope string

// Supported resource scopes.
const (
	Namespaced    Scope = "Namespaced"
	ClusterScoped Scope = "Cluster"
)

// ResourceHandler validates and converts either side of an external/internal resource pair.
// Paired type parameters use E for external resources and I for internal resources.
// T is the destination type, so the same contract supports conversion in either direction.
type ResourceHandler[T any] interface {
	// Validate contains only public-specific rules. Datastore admission owns schema validation.
	Validate() error
	// Convert selects the destination shape and preserves identity and writable spec field names, structure and values.
	// Renaming or transforming writable fields is unsupported.
	Convert() (T, error)
}

// ResourceReader provides HTTP-independent named and paginated reads of external resources.
// A reader owns its pagination contract. Callers pass PageKey unchanged to continue.
type ResourceReader[E any] interface {
	// Get returns one public resource by name or canonical lowercase UUID within the host-resolved scope.
	// UID resolution scans at most 10,000 objects in Kubernetes snapshot pages. Incomplete scans fail with 503.
	Get(context.Context, string) (E, error)
	// List returns a page of public resources. The reader defines filtering and continuation validity.
	List(context.Context, ListOptions) (List[E], error)
}

// ResourceWriter provides mutations independently of read-only resource views.
type ResourceWriter[E any] interface {
	// Create validates and applies writable intent for a new resource. An existing name is rejected.
	// Datastore admission supplies defaults, and the configured field manager owns the supplied fields.
	Create(context.Context, E) (E, error)
	// Update requires RequestOptions.IfMatch from a prior ETag, attached with WithOptions.
	// Its identifier accepts a name or UID. The body's name must match the resolved resource's name.
	// It applies the manager's complete writable intent without forcing ownership conflicts.
	// Omitted fields owned only by this manager are removed or reset to datastore defaults.
	Update(context.Context, string, E) (E, error)
	// Delete requires RequestOptions.IfMatch from a prior ETag, attached with WithOptions.
	// Its identifier accepts a name or UID. UID deletes pin both UID and resourceVersion.
	// Success acknowledges deletion without waiting for finalizers or dependent resources to disappear.
	Delete(context.Context, string, DeleteOptions) error
}

// ResourceServer provides HTTP-independent CRUDL over external resources E, paired with datastore type I by New.
// Create, Get and Update set RequestOptions.ETag when attached with WithOptions.
// List returns Kubernetes snapshot pages. Direct writes use E's JSON field presence.
type ResourceServer[E any] interface {
	ResourceReader[E]
	ResourceWriter[E]
}

// ResourceInfo registers datastore identity and enabled operations separately from resource values.
// Empty Verbs enables no operations. An empty FieldManager uses the shared "nvke-resource" manager.
type ResourceInfo struct {
	GVK          schema.GroupVersionKind
	Resource     string
	Scope        Scope
	Verbs        []Operation
	HasStatus    bool
	FieldManager string
}

// ClientConfig supplies datastore access and trusted request scope.
// The engine does not implement caller authentication or authorization.
type ClientConfig struct {
	Datastore *rest.Config
	Surface   string
	// Namespace is required only for namespaced resources and resolves scope once per operation.
	// The trusted host supplies it. The namespace must not come from untrusted resource input.
	Namespace func(context.Context) (string, error)
	// CreateNamespace runs on Create, after Namespace and before the object is written.
	// Reads do not call it. Nil skips it.
	CreateNamespace func(context.Context, string) error
	// Naming selects the HTTP contract. Its zero value uses snake_case.
	Naming Naming
}

// RequestOptions carries concurrency information for one operation.
// IfMatch is the required resourceVersion. Create, Get and Update populate ETag on success.
// Allocate a fresh value for each call and do not share it across goroutines.
type RequestOptions struct {
	IfMatch string
	ETag    string
	body    map[string]any
}

type optionsKey struct{}

// WithOptions attaches per-call concurrency options to a context without changing CRUDL signatures.
func WithOptions(ctx context.Context, opts *RequestOptions) context.Context {
	return context.WithValue(ctx, optionsKey{}, opts)
}

// requestOptions returns this call's options, or empty options when none were supplied.
func requestOptions(ctx context.Context) *RequestOptions {
	if opts, ok := ctx.Value(optionsKey{}).(*RequestOptions); ok && opts != nil {
		return opts
	}
	return &RequestOptions{}
}

// List contains one bounded public page. Its reader defines continuation consistency.
type List[E any] struct {
	Items   []E    `json:"items" description:"The resources in this page."`
	PageKey string `json:"pageKey" description:"An opaque continuation for the next page. Empty on the last page."`
	HasMore bool   `json:"hasMore" description:"Whether another page is available."`
}

const (
	// DefaultMaxBodyBytes is the default limit on a public JSON request body.
	DefaultMaxBodyBytes = 1 << 20
	// MaxRequestTimeout is the default and maximum public request deadline.
	MaxRequestTimeout = 30 * time.Second
	// DefaultPageSize is the number of results returned when no page size is supplied.
	DefaultPageSize = 100
	// MaxPageSize is the largest permitted public page size.
	MaxPageSize = 500
	// MaxPageKeyBytes bounds an opaque continuation supplied by a caller.
	MaxPageKeyBytes = 16384
	// MaxFieldSelectorBytes bounds a public field selector before parsing it.
	MaxFieldSelectorBytes = 4096
	// MaxCatalogSourceItems bounds each catalog source or dependency scan before public filtering.
	MaxCatalogSourceItems = 10000
)

// ListOptions are the only public list controls.
type ListOptions struct {
	PageSize int
	PageKey  string
	// FieldSelector matches the string fields explicitly enabled by a read registration.
	FieldSelector string
}

// DeleteOptions are the only public delete controls.
type DeleteOptions struct{ PropagationPolicy string }

// ServerOptions configures WithLimits. Zero values use its default body size and deadline.
type ServerOptions struct {
	MaxBodyBytes   int64
	RequestTimeout time.Duration
	// Naming formats errors produced before resource dispatch.
	Naming Naming
}
