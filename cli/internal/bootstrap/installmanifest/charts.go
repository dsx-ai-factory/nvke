// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// This is the literal Helmfile profile emitted by the provisioned-seed fixture.
// Reject new graph-affecting features until their chart inputs can be authenticated.
type helmfileState struct {
	HelmDefaults struct {
		Wait        bool
		WaitForJobs bool `yaml:"waitForJobs"`
		Timeout     int
	} `yaml:"helmDefaults"`
	Releases []struct {
		Name      string
		Namespace string
		Chart     string
		Needs     []string
		Values    []yaml.Node
	}
}

func verifyCharts(ctx context.Context, dir string) error {
	raw, err := os.ReadFile(filepath.Join(dir, entrypoint))
	if err != nil {
		return err
	}
	if bytes.Contains(raw, []byte("{{")) {
		return errors.New("templated Helmfile state is unsupported")
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	var state helmfileState
	if err := decoder.Decode(&state); err != nil {
		return fmt.Errorf("decode static Helmfile: %w", err)
	}
	if err := decoder.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) || len(state.Releases) == 0 {
		return errors.New("expected one Helmfile document with releases")
	}
	sums, err := readChartSums(dir)
	if err != nil {
		return err
	}
	used := make(map[string]bool)
	for _, release := range state.Releases {
		if dynamicScalar(release.Name) || dynamicScalar(release.Namespace) || slices.ContainsFunc(release.Needs, dynamicScalar) {
			return errors.New("expected literal release fields")
		}
		path := strings.TrimPrefix(release.Chart, "./")
		if release.Chart != "./"+path || !chartPath.MatchString(path) || sums[path] == "" {
			return fmt.Errorf("release %q requires a checksummed local chart, got %q", release.Name, release.Chart)
		}
		for _, value := range release.Values {
			switch value.Kind {
			case yaml.MappingNode:
				if dynamicValues(&value) {
					return errors.New("expected literal inline values")
				}
			case yaml.ScalarNode:
				if value.ShortTag() != "!!str" || !valuesPath.MatchString(value.Value) {
					return fmt.Errorf("unsupported values path %q", value.Value)
				}
				if _, err := os.Stat(filepath.Join(dir, value.Value)); err != nil {
					return err
				}
			default:
				return errors.New("expected inline values or a local YAML file")
			}
		}
		if used[path] {
			continue
		}
		f, err := os.Open(filepath.Join(dir, path))
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, contextReader{ctx, f})
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != sums[path] {
			return fmt.Errorf("chart digest mismatch for %s", path)
		}
		used[path] = true
	}
	if len(used) != len(sums) {
		return errors.New("chart checksum list contains unused entries")
	}
	return nil
}

func readChartSums(dir string) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "charts.sha256"))
	if err != nil {
		return nil, err
	}
	sums := make(map[string]string)
	for line := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\n"), "\n") {
		sum, path, ok := strings.Cut(line, "  ")
		if !ok || len(sum) != sha256.Size*2 || !chartPath.MatchString(path) || sums[path] != "" {
			return nil, fmt.Errorf("invalid chart checksum entry %q", line)
		}
		sums[path] = sum
	}
	return sums, nil
}

// Helmfile also expands release fields after YAML decoding, when escapes have
// become literal characters. The fixture uses aliases for inline values.
func dynamicScalar(s string) bool {
	return strings.Contains(s, "{{") || strings.HasPrefix(s, "ref+")
}

func dynamicValues(node *yaml.Node) bool {
	if dynamicScalar(node.Value) {
		return true
	}
	return slices.ContainsFunc(node.Content, dynamicValues)
}
