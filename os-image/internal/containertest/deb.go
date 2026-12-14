// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package containertest

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// Deb describes a fixture package for BuildDeb.
type Deb struct {
	Package, Version, Architecture string
	Depends, Provides              []string
	// Files maps a path inside the package to its content.
	Files map[string]string
	// Postinst, when not empty, is the package's postinst maintainer script.
	Postinst string
}

const (
	// fixtureMaintainer is the Maintainer of every fixture package.
	fixtureMaintainer = "nvke-test fixtures <nvke-test@example.com>"
	// debDir holds the packages BuildDeb builds.
	debDir = "/tmp/nvke-debs"
)

// debScript sets the modes of the staged tree in argv[1] and builds it, owned
// by root, into argv[2].
const debScript = `set -eu
find "$1" -type d -exec chmod 0755 {} +
find "$1" -type f -exec chmod 0644 {} +
if [ -f "$1/DEBIAN/postinst" ]; then chmod 0755 "$1/DEBIAN/postinst"; fi
mkdir -p "$(dirname "$2")"
dpkg-deb --root-owner-group --build "$1" "$2"
rm -rf "$1"
`

// BuildDeb builds d with dpkg-deb inside the container and returns the
// package's path there. The control file has Package, Version, Architecture,
// a fixed fixture Maintainer, a Description, Section admin and Priority
// optional, and Depends and Provides only when given. Files are mode 0644 under
// 0755 directories, Postinst a 0755 maintainer script, all owned by root. There
// is one file per Package, Version and Architecture: building the same triple
// again replaces it.
func (c *Container) BuildDeb(t testing.TB, d Deb) string {
	t.Helper()
	if d.Package == "" || d.Version == "" || d.Architecture == "" {
		t.Fatalf("BuildDeb: Package, Version and Architecture are required: %+v", d)
	}
	stage := t.TempDir()
	control := fmt.Sprintf("Package: %s\nVersion: %s\nArchitecture: %s\nMaintainer: %s\nSection: admin\nPriority: optional\n",
		d.Package, d.Version, d.Architecture, fixtureMaintainer)
	if len(d.Depends) > 0 {
		control += "Depends: " + strings.Join(d.Depends, ", ") + "\n"
	}
	if len(d.Provides) > 0 {
		control += "Provides: " + strings.Join(d.Provides, ", ") + "\n"
	}
	control += "Description: nvke test fixture " + d.Package + "\n"
	writeStaged(t, stage, "DEBIAN/control", control)
	if d.Postinst != "" {
		writeStaged(t, stage, "DEBIAN/postinst", d.Postinst)
	}
	for name, content := range d.Files {
		rel := path.Clean(strings.TrimPrefix(name, "/"))
		if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || rel == "DEBIAN" || strings.HasPrefix(rel, "DEBIAN/") {
			t.Fatalf("BuildDeb: file path %q must name a file inside the package", name)
		}
		writeStaged(t, stage, rel, content)
	}
	ctrStage := "/tmp/nvke-deb-stage-" + randomHex(t, 8)
	out := path.Join(debDir, d.Package+"_"+d.Version+"_"+d.Architecture+".deb")
	c.CopyIn(t, stage, ctrStage)
	c.MustExec(t, "sh", "-c", debScript, "sh", ctrStage, out)
	return out
}

func writeStaged(t testing.TB, stage, rel, content string) {
	t.Helper()
	p := filepath.Join(stage, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("BuildDeb: %v", err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("BuildDeb: %v", err)
	}
}
