// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package strictyaml decodes a typed YAML config file, refusing anything a
// lenient decoder would silently drop or reinterpret.
package strictyaml

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	yamlv3 "go.yaml.in/yaml/v3"
	kjson "sigs.k8s.io/json"
)

const (
	errCyclicAlias = "line %d: cyclic YAML alias"
	errMergeTarget = "line %d: merge key requires a mapping or sequence of mappings"
)

// Decode decodes raw, which must hold exactly one YAML document, into v. It
// refuses unknown, case-mismatched and duplicate keys. what names the file in
// errors, such as `authentication config "/etc/auth.yaml"`.
func Decode(what string, raw []byte, v any) error {
	doc, err := parseSingleDocument(what, raw)
	if err != nil {
		return err
	}

	var jsonBytes []byte
	if doc.Kind == yamlv3.DocumentNode && len(doc.Content) == 0 {
		jsonBytes = []byte("null")
	} else {
		val, convErr := nodeToValue(doc, make(map[*yamlv3.Node]bool))
		if convErr != nil {
			return fmt.Errorf("parse %s: %w", what, convErr)
		}
		jsonBytes, err = json.Marshal(val)
		if err != nil {
			return fmt.Errorf("parse %s: %w", what, err)
		}
	}

	// Decoded with sigs.k8s.io/json, NOT sigs.k8s.io/yaml.UnmarshalStrict, which
	// ends in encoding/json and matches keys case-insensitively. There a key
	// spelled two ways is not a duplicate, and the lowercase spelling wins
	// without an error. In the authN config, pathprefixes beside pathPrefixes
	// admits the whole trust domain.
	strictErrs, err := kjson.UnmarshalStrict(jsonBytes, v)
	if err != nil {
		return fmt.Errorf("parse %s: %w", what, err)
	}
	// Fatal, not advisory: UnmarshalStrict reports a duplicate and still keeps the
	// winning value, so ignoring these would load the file with that value.
	if len(strictErrs) > 0 {
		return fmt.Errorf("parse %s: %w", what, errors.Join(strictErrs...))
	}
	return nil
}

func parseSingleDocument(what string, raw []byte) (*yamlv3.Node, error) {
	dec := yamlv3.NewDecoder(bytes.NewReader(raw))

	var first yamlv3.Node
	if err := dec.Decode(&first); err != nil {
		if errors.Is(err, io.EOF) {
			// Named here because a check on the decoded value would report it
			// as a missing apiVersion and send the operator looking elsewhere.
			return nil, fmt.Errorf("%s is empty", what)
		}
		return nil, fmt.Errorf("parse %s: %w", what, err)
	}

	var extra yamlv3.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", what, err)
		}
		return nil, fmt.Errorf("%s contains more than one YAML document", what)
	}
	return &first, nil
}

func nodeToValue(node *yamlv3.Node, active map[*yamlv3.Node]bool) (any, error) {
	if node == nil {
		return nil, errors.New("unresolved YAML alias")
	}
	if active[node] {
		return nil, fmt.Errorf(errCyclicAlias, node.Line)
	}
	active[node] = true
	defer delete(active, node)

	switch node.Kind {
	case yamlv3.DocumentNode:
		if len(node.Content) == 0 {
			return nil, errors.New("empty YAML document")
		}
		return nodeToValue(node.Content[0], active)
	case yamlv3.AliasNode:
		return nodeToValue(node.Alias, active)
	case yamlv3.MappingNode:
		return mappingToValue(node, active)
	case yamlv3.SequenceNode:
		out := make([]any, 0, len(node.Content))
		for _, elem := range node.Content {
			val, err := nodeToValue(elem, active)
			if err != nil {
				return nil, err
			}
			out = append(out, val)
		}
		return out, nil
	case yamlv3.ScalarNode:
		var val any
		if err := node.Decode(&val); err != nil {
			return nil, err
		}
		return val, nil
	}
	return nil, fmt.Errorf("line %d: unsupported YAML node kind %d", node.Line, node.Kind)
}

func mappingToValue(node *yamlv3.Node, active map[*yamlv3.Node]bool) (map[string]any, error) {
	out := make(map[string]any, len(node.Content)/2)
	var mergeNode *yamlv3.Node
	var mergeLine int

	for idx := 0; idx+1 < len(node.Content); idx += 2 {
		keyNode := node.Content[idx]
		valNode := node.Content[idx+1]

		if keyNode.Kind == yamlv3.ScalarNode && keyNode.ShortTag() == "!!merge" {
			if mergeNode != nil {
				return nil, fmt.Errorf("line %d: duplicate key %q", keyNode.Line, "<<")
			}
			mergeNode = valNode
			mergeLine = keyNode.Line
			continue
		}

		key, err := scalarKey(keyNode, active)
		if err != nil {
			return nil, err
		}
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("line %d: duplicate key %q", keyNode.Line, key)
		}

		val, err := nodeToValue(valNode, active)
		if err != nil {
			return nil, err
		}
		out[key] = val
	}

	if mergeNode != nil {
		if err := applyMerge(out, mergeNode, mergeLine, active); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func applyMerge(dst map[string]any, node *yamlv3.Node, line int, active map[*yamlv3.Node]bool) error {
	target, err := resolveAlias(node, active)
	if err != nil {
		return err
	}
	if target == nil {
		return fmt.Errorf(errMergeTarget, line)
	}

	switch target.Kind {
	case yamlv3.MappingNode:
		return mergeMapping(dst, target, active)
	case yamlv3.SequenceNode:
		for _, elem := range target.Content {
			elemTarget, resolveErr := resolveAlias(elem, active)
			if resolveErr != nil {
				return resolveErr
			}
			if elemTarget == nil || elemTarget.Kind != yamlv3.MappingNode {
				return fmt.Errorf(errMergeTarget, line)
			}
			if mergeErr := mergeMapping(dst, elemTarget, active); mergeErr != nil {
				return mergeErr
			}
		}
		return nil
	case yamlv3.DocumentNode, yamlv3.ScalarNode, yamlv3.AliasNode:
		return fmt.Errorf(errMergeTarget, line)
	}
	return fmt.Errorf(errMergeTarget, line)
}

func mergeMapping(dst map[string]any, src *yamlv3.Node, active map[*yamlv3.Node]bool) error {
	if active[src] {
		return fmt.Errorf(errCyclicAlias, src.Line)
	}
	active[src] = true
	defer delete(active, src)

	merged, err := mappingToValue(src, active)
	if err != nil {
		return err
	}
	for key, val := range merged {
		if _, exists := dst[key]; !exists {
			dst[key] = val
		}
	}
	return nil
}

func resolveAlias(node *yamlv3.Node, active map[*yamlv3.Node]bool) (*yamlv3.Node, error) {
	seen := make(map[*yamlv3.Node]bool)
	for node != nil && node.Kind == yamlv3.AliasNode {
		if active[node] || seen[node] {
			return nil, fmt.Errorf(errCyclicAlias, node.Line)
		}
		seen[node] = true
		node = node.Alias
	}
	return node, nil
}

func scalarKey(node *yamlv3.Node, active map[*yamlv3.Node]bool) (string, error) {
	resolved, err := resolveAlias(node, active)
	if err != nil {
		return "", err
	}
	if resolved == nil || resolved.Kind != yamlv3.ScalarNode {
		return "", fmt.Errorf("line %d: non-scalar map key", node.Line)
	}

	var val any
	if err = resolved.Decode(&val); err != nil {
		return "", err
	}
	switch typed := val.(type) {
	case nil:
		return "null", nil
	case string:
		return typed, nil
	case bool:
		return strconv.FormatBool(typed), nil
	case int:
		return strconv.Itoa(typed), nil
	case int64:
		return strconv.FormatInt(typed, 10), nil
	case uint64:
		return strconv.FormatUint(typed, 10), nil
	case float64:
		return strconv.FormatFloat(typed, 'g', -1, 64), nil
	case time.Time:
		return typed.Format(time.RFC3339Nano), nil
	default:
		return fmt.Sprint(typed), nil
	}
}
