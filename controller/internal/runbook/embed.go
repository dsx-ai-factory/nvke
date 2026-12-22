// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package runbook

import (
	"embed"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strings"
)

//go:embed scripts/*.sh
var scriptsFS embed.FS

const (
	runbookNamePattern = `^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`
)

// Script returns the controller-owned embedded script for the named runbook.
func Script(name string) (string, error) {
	if err := validateName(name); err != nil {
		return "", err
	}

	b, err := scriptsFS.ReadFile(path.Join("scripts", name+".sh"))
	if err != nil {
		return "", fmt.Errorf("embedded runbook %q not found: %w", name, err)
	}
	return string(b), nil
}

func validateName(name string) error {
	valid, err := regexp.MatchString(runbookNamePattern, name)
	if err != nil {
		return fmt.Errorf("compile runbook name pattern: %w", err)
	}
	if !valid {
		return fmt.Errorf("invalid runbook name %q", name)
	}
	return nil
}

// Names lists all embedded runbook names (filename without the .sh suffix).
func Names() []string {
	entries, _ := fs.ReadDir(scriptsFS, "scripts")
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, strings.TrimSuffix(e.Name(), ".sh"))
	}
	sort.Strings(out)
	return out
}
