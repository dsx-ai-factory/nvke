// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package release

import (
	"fmt"
	"slices"
	"strings"
)

// Roots are the packages a layout installs by name beside the base: its own
// depends. The base names the kernel and the bootloader of its architecture, but
// not a layout's packages, which differ between images of one architecture, so
// the closure step installs them by name or removes them. Each is a package
// name: a version constraint is dropped, because the suite holds the locked
// version only. An alternative ("a | b") is an error: a root is one package.
func Roots(spec *Release, layout string) ([]string, error) {
	i := slices.IndexFunc(spec.Spec.Layouts, func(l Layout) bool { return l.Name == layout })
	if i < 0 {
		return nil, fmt.Errorf("spec has no layout %q", layout)
	}
	var out []string
	for _, r := range spec.Spec.Layouts[i].Depends {
		if strings.Contains(r, "|") {
			return nil, fmt.Errorf("root %q is an alternative, and a root is one package", r)
		}
		if name := relationName(r); !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out, nil
}
