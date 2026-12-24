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

	yamlv3 "go.yaml.in/yaml/v3"
	kjson "sigs.k8s.io/json"
)

const (
	errCyclicAlias   = "line %d: cyclic YAML alias"
	errMergeTarget   = "line %d: merge key requires a mapping or sequence of mappings"
	tagTimestamp     = "!!timestamp"
	maxExpandedNodes = 100_000
)

type converter struct {
	active map[*yamlv3.Node]bool
	steps  int
}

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
		conv := &converter{active: make(map[*yamlv3.Node]bool)}
		val, convErr := conv.nodeToValue(doc)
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

func (c *converter) step(line int) error {
	c.steps++
	if c.steps > maxExpandedNodes {
		return fmt.Errorf("line %d: YAML expansion limit exceeded", line)
	}
	return nil
}

func (c *converter) nodeToValue(node *yamlv3.Node) (any, error) {
	if node == nil {
		return nil, errors.New("unresolved YAML alias")
	}
	if err := c.step(node.Line); err != nil {
		return nil, err
	}
	if c.active[node] {
		return nil, fmt.Errorf(errCyclicAlias, node.Line)
	}
	c.active[node] = true
	defer delete(c.active, node)

	switch node.Kind {
	case yamlv3.DocumentNode:
		if len(node.Content) == 0 {
			return nil, errors.New("empty YAML document")
		}
		return c.nodeToValue(node.Content[0])
	case yamlv3.AliasNode:
		return c.nodeToValue(node.Alias)
	case yamlv3.MappingNode:
		return c.mappingToValue(node)
	case yamlv3.SequenceNode:
		out := make([]any, 0, len(node.Content))
		for _, elem := range node.Content {
			val, err := c.nodeToValue(elem)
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
		if node.ShortTag() == tagTimestamp {
			return node.Value, nil
		}
		return val, nil
	}
	return nil, fmt.Errorf("line %d: unsupported YAML node kind %d", node.Line, node.Kind)
}

func (c *converter) mappingToValue(node *yamlv3.Node) (map[string]any, error) {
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

		key, err := c.scalarKey(keyNode)
		if err != nil {
			return nil, err
		}
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("line %d: duplicate key %q", keyNode.Line, key)
		}

		val, err := c.nodeToValue(valNode)
		if err != nil {
			return nil, err
		}
		out[key] = val
	}

	if mergeNode != nil {
		if err := c.applyMerge(out, mergeNode, mergeLine); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (c *converter) applyMerge(dst map[string]any, node *yamlv3.Node, line int) error {
	target, err := c.resolveAlias(node)
	if err != nil {
		return err
	}
	if target == nil {
		return fmt.Errorf(errMergeTarget, line)
	}

	switch target.Kind {
	case yamlv3.MappingNode:
		return c.mergeMapping(dst, target)
	case yamlv3.SequenceNode:
		for _, elem := range target.Content {
			elemTarget, resolveErr := c.resolveAlias(elem)
			if resolveErr != nil {
				return resolveErr
			}
			if elemTarget == nil || elemTarget.Kind != yamlv3.MappingNode {
				return fmt.Errorf(errMergeTarget, line)
			}
			if mergeErr := c.mergeMapping(dst, elemTarget); mergeErr != nil {
				return mergeErr
			}
		}
		return nil
	case yamlv3.DocumentNode, yamlv3.ScalarNode, yamlv3.AliasNode:
		return fmt.Errorf(errMergeTarget, line)
	}
	return fmt.Errorf(errMergeTarget, line)
}

func (c *converter) mergeMapping(dst map[string]any, src *yamlv3.Node) error {
	if err := c.step(src.Line); err != nil {
		return err
	}
	if c.active[src] {
		return fmt.Errorf(errCyclicAlias, src.Line)
	}
	c.active[src] = true
	defer delete(c.active, src)

	merged, err := c.mappingToValue(src)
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

func (c *converter) resolveAlias(node *yamlv3.Node) (*yamlv3.Node, error) {
	seen := make(map[*yamlv3.Node]bool)
	for node != nil && node.Kind == yamlv3.AliasNode {
		if err := c.step(node.Line); err != nil {
			return nil, err
		}
		if c.active[node] || seen[node] {
			return nil, fmt.Errorf(errCyclicAlias, node.Line)
		}
		seen[node] = true
		node = node.Alias
	}
	return node, nil
}

func (c *converter) scalarKey(node *yamlv3.Node) (string, error) {
	resolved, err := c.resolveAlias(node)
	if err != nil {
		return "", err
	}
	if resolved == nil || resolved.Kind != yamlv3.ScalarNode {
		return "", fmt.Errorf("line %d: non-scalar map key", node.Line)
	}
	var val any
	if err := resolved.Decode(&val); err != nil {
		return "", err
	}
	if resolved.ShortTag() == tagTimestamp {
		return resolved.Value, nil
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
	default:
		return fmt.Sprint(typed), nil
	}
}
