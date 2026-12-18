// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"
)

// LoadInfrastructureTemplates reads deployment configuration once, before reconciliation starts.
// Restart the manager to apply changes to the mounted ConfigMap.
func LoadInfrastructureTemplates(directory string) (map[string]string, error) {
	templates := make(map[string]string, 3)
	for _, key := range []string{clusterTemplateKey, controlPlaneTemplateKey, nodePoolTemplateKey} {
		path := filepath.Join(directory, key)
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read infrastructure template %s: %w", path, err)
		}
		body := string(data)
		if strings.TrimSpace(body) == "" {
			return nil, fmt.Errorf("infrastructure template %s must not be empty", path)
		}
		if _, err := template.New(key).Option("missingkey=error").Parse(body); err != nil {
			return nil, fmt.Errorf("parse infrastructure template %s: %w", path, err)
		}
		templates[key] = body
	}
	return templates, nil
}
