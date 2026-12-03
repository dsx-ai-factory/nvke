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
	"unicode"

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
		schema.Description = spellLeadingTypeName(schema.Description, spec.Components.Schemas)
		return nil
	})
}

// keptLeadingWords are product or protocol names that start a description and are not Go type names.
var keptLeadingWords = map[string]bool{"NICo": true, "ETag": true}

// spellLeadingTypeName rewrites a description that opens with a Go type name, such as NodePool or
// ClaimMapping, as words ("Node pool"). Doc comments on struct types begin with the type name, which
// is not part of the public contract. Names of schemas published in the document are kept.
func spellLeadingTypeName(description string, published openapi3.Schemas) string {
	end := strings.IndexFunc(description, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	if end < 0 {
		// A description that is only an identifier is a reference, not a sentence about a Go type.
		return description
	}
	word := description[:end]
	if _, exists := published[word]; exists || keptLeadingWords[word] {
		return description
	}
	parts := splitCamel(word)
	if len(parts) < 2 || word == strings.ToUpper(word) || !unicode.IsUpper([]rune(word)[0]) {
		return description
	}
	for i, part := range parts {
		if i > 0 && part != strings.ToUpper(part) {
			parts[i] = strings.ToLower(part)
		}
	}
	return strings.Join(parts, " ") + description[end:]
}

// splitCamel splits an identifier into words, keeping acronyms such as JWT or CIDR together.
func splitCamel(name string) []string {
	runes := []rune(name)
	var words []string
	start := 0
	for i := 1; i < len(runes); i++ {
		boundary := unicode.IsUpper(runes[i]) && (unicode.IsLower(runes[i-1]) || unicode.IsDigit(runes[i-1]) ||
			unicode.IsUpper(runes[i-1]) && i+1 < len(runes) && unicode.IsLower(runes[i+1]))
		if boundary {
			words = append(words, string(runes[start:i]))
			start = i
		}
	}
	return append(words, string(runes[start:]))
}
