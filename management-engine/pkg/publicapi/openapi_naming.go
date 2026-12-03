// SPDX-License-Identifier: Apache-2.0

// This file resolves published resource names and applies HTTP naming to schemas and descriptions.

package publicapi

import (
	"cmp"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

var descriptionIdentifier = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// publicName shares the naming rule used by schemas, operations and descriptions.
func publicName(description resource.Description) string {
	if description.ReadOnly {
		return description.Info.GVK.Kind
	}
	return strings.TrimPrefix(description.PublicType.Name(), "Public")
}

// kindNames includes every surface because descriptions can mention resources published elsewhere.
func kindNames(surfaces []Surface) (*strings.Replacer, error) {
	published := map[string]string{}
	for _, surface := range surfaces {
		for _, registration := range surface.Registrations {
			description := registration.Describe()
			if len(description.Routes) == 0 {
				continue
			}
			kind, name := description.Info.GVK.Kind, publicName(description)
			if previous, found := published[kind]; found && previous != name {
				return nil, fmt.Errorf("kind %s is published as both %s and %s", kind, previous, name)
			}
			published[kind] = name
		}
	}
	// Longer names, including unchanged ones, shield their prefixes from replacement.
	kinds := slices.SortedFunc(maps.Keys(published), func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b))
	})
	var pairs []string
	for _, kind := range kinds {
		pairs = append(pairs, kind, published[kind])
	}
	return strings.NewReplacer(pairs...), nil
}

// nameSchemas documents constraints and applies surface naming after canonical schema projection.
// Only declared properties are renamed: map keys, enum values, patterns, and literal defaults are data.
func nameSchemas(spec *openapi3.T, naming resource.Naming, published *strings.Replacer) error {
	fields := map[string]string{}
	if err := spec.WalkSchemas(func(_ string, ref *openapi3.SchemaRef) error {
		for name := range ref.Value.Properties {
			fields[name] = naming.FieldName(name)
		}
		return nil
	}); err != nil {
		return err
	}
	return spec.WalkSchemas(func(path string, ref *openapi3.SchemaRef) error {
		if err := describeConstraints(path, ref); err != nil {
			return err
		}
		schema := ref.Value
		if schema.Properties != nil {
			properties := openapi3.Schemas{}
			for _, name := range slices.Sorted(maps.Keys(schema.Properties)) {
				wireName := naming.FieldName(name)
				if _, exists := properties[wireName]; exists {
					return fmt.Errorf("%s: property %q collides as %q", path, name, wireName)
				}
				properties[wireName] = schema.Properties[name]
			}
			schema.Properties = properties
		}
		for i, name := range schema.Required {
			schema.Required[i] = naming.FieldName(name)
		}
		// CEL messages have already become prose. Replace complete field identifiers only.
		// Rules are omitted because CEL uses the canonical datastore field names.
		schema.Description = descriptionIdentifier.ReplaceAllStringFunc(schema.Description, func(word string) string {
			if name, exists := fields[word]; exists {
				return name
			}
			return word
		})
		schema.Description = published.Replace(schema.Description)
		return nil
	})
}
