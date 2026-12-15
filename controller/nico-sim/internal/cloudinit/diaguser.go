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

	var cfg map[string]interface{}
	if err := yaml.Unmarshal([]byte(body), &cfg); err != nil {
		return userData // unparseable, return unchanged
	}
	if cfg == nil {
		cfg = make(map[string]interface{})
	}

	diagUser := map[string]interface{}{
		"name":              user,
		"plain_text_passwd": password,
		"lock_passwd":       false,
		"sudo":              "ALL=(ALL) NOPASSWD:ALL",
		"shell":             "/bin/bash",
	}

	// Merge into existing users list or create one.
	if existing, ok := cfg["users"].([]interface{}); ok {
		cfg["users"] = append(existing, diagUser)
	} else {
		// "default" preserves the image's default user (e.g. dgxc-admin).
		cfg["users"] = []interface{}{"default", diagUser}
	}

	// Ensure password auth is enabled for SSH.
	cfg["ssh_pwauth"] = true

	out, err := yaml.Marshal(cfg)
	if err != nil {
		return userData
	}
	return header + string(out)
}

// SplitCloudConfigHeader splits leading cloud-init header lines (#cloud-config,
// optionally preceded by "## template: jinja", plus immediately following
// comment lines) from the YAML body.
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
