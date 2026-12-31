// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest

import (
	"fmt"
	"regexp"

	"github.com/dsx-ai-factory/nvke/cli/schemas/v1alpha1"
)

// ComponentValues holds the values that install-time settings send to a bundle, by component and then by field path.
type ComponentValues map[string]map[string]any

// artifactKey matches a key of a field path that selects an image.
var artifactKey = regexp.MustCompile(`(?i)(^|\.)(image|repository|registry|tag|digest)(\.|\[|$)`)

// ResolveSettings returns the value of each install-time setting of one bundle.
// sources holds the value of each source that nvkectl resolves, by source name.
// It rejects two settings for the same field, a setting that selects an image and a source without a value in sources.
func ResolveSettings(settings []v1alpha1.InstallTimeSetting, sources map[string]any) (ComponentValues, error) {
	values := ComponentValues{}
	for i, setting := range settings {
		component, path := setting.To.Component, setting.To.Path
		if _, set := values[component][path]; set {
			return nil, fmt.Errorf("installTimeSettings[%d]: another setting already sets %s of component %s", i, path, component)
		}
		if artifactKey.MatchString(path) {
			return nil, fmt.Errorf("installTimeSettings[%d]: %s of component %s selects an artifact, which a setting must not change", i, path, component)
		}
		value := setting.Value
		if setting.From != "literal" {
			resolved, known := sources[setting.From]
			if !known {
				return nil, fmt.Errorf("installTimeSettings[%d]: nvkectl has no value for source %s", i, setting.From)
			}
			value = resolved
		}
		if values[component] == nil {
			values[component] = map[string]any{}
		}
		values[component][path] = value
	}
	return values, nil
}
