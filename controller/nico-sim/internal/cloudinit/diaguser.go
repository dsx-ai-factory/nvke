// SPDX-FileCopyrightText: Copyright (c) 2025 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cloudinit

import (
	"strings"

	"go.yaml.in/yaml/v4"
)

// InjectDiagUser merges a diagnostic SSH user into cloud-init user-data.
// If the user-data is not a #cloud-config document, it is returned unchanged.
// The injected user has passwordless sudo for diagnostic command execution.
func InjectDiagUser(userData, user, password string) string {
	header, body, ok := SplitCloudConfigHeader(userData)
	if !ok {
		return userData
	}

	// Mutate the YAML node tree rather than a decoded map: cloud-init renders
	// Jinja before parsing YAML, so map round-tripping would drop commented
	// Jinja statements, reorder keys, and re-quote scalars (e.g. turning
	// single quotes inside {{ ... }} into '').
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(body), &doc); err != nil {
		return userData // unparseable, return unchanged
	}
	root := mappingRoot(&doc)
	if root == nil {
		return userData
	}

	var diagUserNode yaml.Node
	if err := diagUserNode.Encode(map[string]any{
		"name":              user,
		"plain_text_passwd": password,
		"lock_passwd":       false,
		"sudo":              "ALL=(ALL) NOPASSWD:ALL",
		"shell":             "/bin/bash",
	}); err != nil {
		return userData
	}

	// Merge into existing users list or create one.
	if usersVal := findMappingValue(root, "users"); usersVal != nil && usersVal.Kind == yaml.SequenceNode {
		usersVal.Content = append(usersVal.Content, &diagUserNode)
	} else {
		// "default" preserves the image's default user (e.g. dgxc-admin).
		setMappingValue(root, "users", &yaml.Node{
			Kind: yaml.SequenceNode,
			Tag:  "!!seq",
			Content: []*yaml.Node{
				{Kind: yaml.ScalarNode, Tag: "!!str", Value: "default"},
				&diagUserNode,
			},
		})
	}

	// Ensure password auth is enabled for SSH.
	setMappingValue(root, "ssh_pwauth", &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "true"})

	out, err := yaml.Marshal(&doc)
	if err != nil {
		return userData
	}
	return header + string(out)
}

func mappingRoot(doc *yaml.Node) *yaml.Node {
	switch {
	case doc.Kind == 0 || len(doc.Content) == 0:
		root := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		*doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root}}
		return root
	case doc.Content[0].Kind == yaml.ScalarNode && doc.Content[0].Tag == "!!null":
		root := &yaml.Node{
			Kind:        yaml.MappingNode,
			Tag:         "!!map",
			HeadComment: doc.Content[0].HeadComment,
			FootComment: doc.Content[0].FootComment,
		}
		doc.Content[0] = root
		return root
	case doc.Content[0].Kind == yaml.MappingNode:
		return doc.Content[0]
	default:
		return nil
	}
}

func findMappingValue(m *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Kind == yaml.ScalarNode && m.Content[i].Value == key {
			return m.Content[i+1]
		}
	}
	return nil
}

func setMappingValue(m *yaml.Node, key string, val *yaml.Node) {
	for i := 0; i+1 < len(m.Content); i += 2 {
		if m.Content[i].Kind == yaml.ScalarNode && m.Content[i].Value == key {
			val.HeadComment = m.Content[i+1].HeadComment
			val.LineComment = m.Content[i+1].LineComment
			val.FootComment = m.Content[i+1].FootComment
			m.Content[i+1] = val
			return
		}
	}
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key},
		val,
	)
}

// SplitCloudConfigHeader splits leading cloud-init header lines (#cloud-config,
// optionally preceded by "## template: jinja", plus immediately following
// comment or blank lines) from the YAML body.
func SplitCloudConfigHeader(userData string) (header, body string, ok bool) {
	ss := strings.Split(userData, "\n")

	isJinja := len(ss) >= 2 &&
		strings.TrimRight(ss[0], " \t\r") == "## template: jinja" &&
		strings.TrimRight(ss[1], " \t\r") == "#cloud-config"

	isCloudConfig := strings.TrimRight(ss[0], " \t\r") == "#cloud-config" || isJinja
	if !isCloudConfig {
		return "", userData, false
	}

	// Find the first non-comment line
	i := 0
	for _, line := range ss {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			break
		}
		i++
	}

	// If the last line was empty, decrement i
	if i == len(ss) && ss[i-1] == "" {
		i--
	}

	header = strings.Join(ss[:i], "\n") + "\n"
	body = strings.Join(ss[i:], "\n")
	return header, body, true
}
