// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadInfrastructureTemplates(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"valid", `{ "cluster": {{ .Cluster }} }`, ""},
		{"missing", "{}", "read infrastructure template"},
		{"blank", " \n", "must not be empty"},
		{"invalid syntax", "{{", "parse infrastructure template"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, key := range []string{clusterTemplateKey, controlPlaneTemplateKey, nodePoolTemplateKey} {
				if tc.name == "missing" && key == nodePoolTemplateKey {
					continue
				}
				if err := os.WriteFile(filepath.Join(dir, key), []byte(tc.body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			templates, err := LoadInfrastructureTemplates(dir)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("got %v, want %s", err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, clusterTemplateKey), []byte("changed"), 0600); err != nil {
				t.Fatal(err)
			}
			if templates[clusterTemplateKey] != tc.body {
				t.Fatal("loaded template changed after startup")
			}
		})
	}
}
