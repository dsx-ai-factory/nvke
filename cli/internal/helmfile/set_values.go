// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helmfile

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// namedEntryPath splits a path that ends in [name=NAME].value into the path of the list and the name of the entry.
var namedEntryPath = regexp.MustCompile(`^(.+)\[name=(.+)\]\.value$`)

// SetValues sets chart values on releases of the unpacked bundle in dir.
// values holds the value of each path, by release name. A path is dot-separated value keys.
// The suffix [name=NAME].value sets the string value of one named entry of a list and keeps the other entries.
// A set value replaces the bundle's own value of the path. SetValues fails for a release that the bundle does not have.
func SetValues(dir string, values map[string]map[string]any) error {
	entrypoint := filepath.Join(dir, Entrypoint)
	raw, err := os.ReadFile(entrypoint)
	if err != nil {
		return err
	}
	var document yaml.Node
	if err := yaml.Unmarshal(raw, &document); err != nil {
		return fmt.Errorf("decode %s: %w", Entrypoint, err)
	}
	releases := map[string]*yaml.Node{}
	for _, release := range mappingValue(document.Content[0], "releases").Content {
		name := mappingValue(release, "name")
		if name == nil {
			continue
		}
		if _, wanted := values[name.Value]; wanted && releases[name.Value] != nil {
			return fmt.Errorf("the bundle has more than one release %q", name.Value)
		}
		releases[name.Value] = release
	}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		release := releases[name]
		if release == nil {
			return fmt.Errorf("the bundle has no release %q", name)
		}
		override, err := releaseOverride(dir, release, values[name])
		if err != nil {
			return fmt.Errorf("release %q: %w", name, err)
		}
		encoded, err := yaml.Marshal(override)
		if err != nil {
			return fmt.Errorf("release %q: %w", name, err)
		}
		// The last values entry of a release wins.
		file := "values/install-time-" + name + ".yaml"
		if err := os.MkdirAll(filepath.Join(dir, "values"), 0o700); err != nil {
			return err
		}
		f, err := os.OpenFile(filepath.Join(dir, file), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = f.Write(encoded)
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		releaseValues := mappingValue(release, "values")
		if releaseValues == nil {
			releaseValues = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
			release.Content = append(release.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "values"}, releaseValues)
		}
		releaseValues.Content = append(releaseValues.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: file})
	}
	encoded, err := yaml.Marshal(&document)
	if err != nil {
		return fmt.Errorf("encode %s: %w", Entrypoint, err)
	}
	return os.WriteFile(entrypoint, encoded, 0o600)
}

// releaseOverride returns the chart values that set every path in paths on release.
func releaseOverride(dir string, release *yaml.Node, paths map[string]any) (map[string]any, error) {
	override := map[string]any{}
	for _, valuePath := range slices.Sorted(maps.Keys(paths)) {
		keys, value, replace := strings.Split(valuePath, "."), paths[valuePath], false
		if named := namedEntryPath.FindStringSubmatch(valuePath); named != nil {
			keys = strings.Split(named[1], ".")
			text, isText := value.(string)
			if !isText {
				return nil, fmt.Errorf("%s: a named entry takes a string value, got %T", valuePath, value)
			}
			// A second entry of the same list adds to the first.
			var entries any
			entries, replace = lookup(override, keys)
			if !replace {
				var err error
				if entries, err = bundledValue(dir, release, keys); err != nil {
					return nil, fmt.Errorf("%s: %w", valuePath, err)
				}
			}
			list, isList := entries.([]any)
			if !isList && entries != nil {
				return nil, fmt.Errorf("%s: %s is not a list", valuePath, named[1])
			}
			value = withNamedEntry(list, named[2], text)
		}
		if !setKey(override, keys, value, replace) {
			return nil, fmt.Errorf("%s: another set value holds this path or a part of it", valuePath)
		}
	}
	return override, nil
}

// withNamedEntry returns entries with the value of the entry called name set to value.
func withNamedEntry(entries []any, name, value string) []any {
	updated, found := make([]any, 0, len(entries)+1), false
	for _, entry := range entries {
		if fields, isMap := entry.(map[string]any); isMap && fields["name"] == name {
			entry, found = map[string]any{"name": name, "value": value}, true
		}
		updated = append(updated, entry)
	}
	if !found {
		updated = append(updated, map[string]any{"name": name, "value": value})
	}
	return updated
}

// bundledValue returns the value at keys that release has in the bundle.
// Helm takes a list from the last values entry that sets it, or from the chart's default values.
func bundledValue(dir string, release *yaml.Node, keys []string) (any, error) {
	layer, err := chartDefaultValues(filepath.Join(dir, mappingValue(release, "chart").Value))
	if err != nil {
		return nil, err
	}
	value, _ := lookup(layer, keys)
	if releaseValues := mappingValue(release, "values"); releaseValues != nil {
		for _, entry := range releaseValues.Content {
			layer = nil
			if entry.Kind == yaml.ScalarNode {
				raw, err := os.ReadFile(filepath.Join(dir, entry.Value))
				if err != nil {
					return nil, err
				}
				err = yaml.Unmarshal(raw, &layer)
				if err != nil {
					return nil, fmt.Errorf("decode %s: %w", entry.Value, err)
				}
			} else if err := entry.Decode(&layer); err != nil {
				return nil, err
			}
			if set, found := lookup(layer, keys); found {
				value = set
			}
		}
	}
	return value, nil
}

// chartDefaultValues reads values.yaml from the chart archive at chart.
func chartDefaultValues(chart string) (map[string]any, error) {
	f, err := os.Open(chart)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	archive := tar.NewReader(gz)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if matched, _ := path.Match("*/values.yaml", header.Name); !matched {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(archive, maxMetadataBytes+1))
		if err != nil {
			return nil, err
		}
		if len(raw) > maxMetadataBytes {
			return nil, fmt.Errorf("%s of %s exceeds %d MiB", header.Name, filepath.Base(chart), maxMetadataBytes>>20)
		}
		var values map[string]any
		if err := yaml.Unmarshal(raw, &values); err != nil {
			return nil, fmt.Errorf("decode %s of %s: %w", header.Name, filepath.Base(chart), err)
		}
		return values, nil
	}
}

// lookup returns the value at keys in values. found is false when values does not set the path.
func lookup(values map[string]any, keys []string) (value any, found bool) {
	for i, key := range keys {
		value, found = values[key]
		if !found || i == len(keys)-1 {
			return value, found
		}
		// A value that is not a map removes what an earlier values entry set below it.
		if values, found = value.(map[string]any); !found {
			return nil, true
		}
	}
	return nil, false
}

// setKey sets the value at keys in values. It reports false when values already holds the path, unless replace is set,
// and when a part of the path holds a value that is not a map.
func setKey(values map[string]any, keys []string, value any, replace bool) bool {
	for _, key := range keys[:len(keys)-1] {
		next, isMap := values[key].(map[string]any)
		if _, set := values[key]; set && !isMap {
			return false
		}
		if !isMap {
			next = map[string]any{}
			values[key] = next
		}
		values = next
	}
	last := keys[len(keys)-1]
	if _, set := values[last]; set && !replace {
		return false
	}
	values[last] = value
	return true
}

// mappingValue returns the value of key in the mapping node. It returns nil when the mapping has no such key.
func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}
