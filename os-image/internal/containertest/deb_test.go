// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package containertest

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// debFields reads every control field of the package at p.
func debFields(t *testing.T, c *Container, p string) map[string]string {
	t.Helper()
	fields := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(c.MustExec(t, "dpkg-deb", "--field", p)), "\n") {
		k, v, ok := strings.Cut(line, ": ")
		require.True(t, ok, "control line %q", line)
		fields[k] = v
	}
	return fields
}

// tarListing maps each path in a `tar -tv` listing to its mode and owner.
func tarListing(t *testing.T, out string) map[string]string {
	t.Helper()
	entries := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Fields(line)
		require.GreaterOrEqual(t, len(f), 6, "tar line %q", line)
		entries[f[len(f)-1]] = f[0] + " " + f[1]
	}
	return entries
}

// debFile returns the content of path inside the package at p.
func debFile(t *testing.T, c *Container, p, path string) string {
	t.Helper()
	return c.MustExec(t, "sh", "-c", `dpkg-deb --fsys-tarfile "$1" | tar -xOf - "./$2"`, "sh", p, path)
}

func TestBuildDeb(t *testing.T) {
	full := Deb{
		Package:      "nvke-fixture-full",
		Version:      "1:1.2-3",
		Architecture: "all",
		Depends:      []string{"nvke-fixture-dep (>= 1.0)", "nvke-fixture-other"},
		Provides:     []string{"nvke-fixture-virtual"},
		Files: map[string]string{
			"usr/share/nvke-fixture/hello.txt":     "hello\n",
			"/etc/nvke-fixture/conf.d/nested.conf": "key=value\n",
		},
		Postinst: "#!/bin/sh\nset -e\necho configured\n",
	}
	minimal := Deb{
		Package:      "nvke-fixture-minimal",
		Version:      "0.1",
		Architecture: "arm64",
		Files:        map[string]string{"usr/lib/nvke-fixture/data": "data\n"},
	}
	tests := []struct {
		name          string
		deb           Deb
		wantFields    map[string]string
		wantAbsent    []string
		wantContents  map[string]string
		wantPostinst  bool
		wantFileBytes map[string]string
	}{
		{
			name: "every field",
			deb:  full,
			wantFields: map[string]string{
				"Package":      "nvke-fixture-full",
				"Version":      "1:1.2-3",
				"Architecture": "all",
				"Section":      "admin",
				"Priority":     "optional",
				"Depends":      "nvke-fixture-dep (>= 1.0), nvke-fixture-other",
				"Provides":     "nvke-fixture-virtual",
			},
			wantContents: map[string]string{
				"./":                                    "drwxr-xr-x root/root",
				"./usr/":                                "drwxr-xr-x root/root",
				"./usr/share/":                          "drwxr-xr-x root/root",
				"./usr/share/nvke-fixture/":             "drwxr-xr-x root/root",
				"./usr/share/nvke-fixture/hello.txt":    "-rw-r--r-- root/root",
				"./etc/":                                "drwxr-xr-x root/root",
				"./etc/nvke-fixture/":                   "drwxr-xr-x root/root",
				"./etc/nvke-fixture/conf.d/":            "drwxr-xr-x root/root",
				"./etc/nvke-fixture/conf.d/nested.conf": "-rw-r--r-- root/root",
			},
			wantPostinst: true,
			wantFileBytes: map[string]string{
				"usr/share/nvke-fixture/hello.txt":    "hello\n",
				"etc/nvke-fixture/conf.d/nested.conf": "key=value\n",
			},
		},
		{
			name: "no Depends, Provides or Postinst",
			deb:  minimal,
			wantFields: map[string]string{
				"Package":      "nvke-fixture-minimal",
				"Version":      "0.1",
				"Architecture": "arm64",
				"Section":      "admin",
				"Priority":     "optional",
			},
			wantAbsent: []string{"Depends", "Provides"},
			wantContents: map[string]string{
				"./":                          "drwxr-xr-x root/root",
				"./usr/":                      "drwxr-xr-x root/root",
				"./usr/lib/":                  "drwxr-xr-x root/root",
				"./usr/lib/nvke-fixture/":     "drwxr-xr-x root/root",
				"./usr/lib/nvke-fixture/data": "-rw-r--r-- root/root",
			},
			wantFileBytes: map[string]string{"usr/lib/nvke-fixture/data": "data\n"},
		},
	}
	forBases(t, func(t *testing.T, rt, base string) {
		c := toolContainer(t, rt, base)
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				p := c.BuildDeb(t, tt.deb)
				fields := debFields(t, c, p)
				for k, v := range tt.wantFields {
					assert.Equal(t, v, fields[k], "field %s", k)
				}
				for _, k := range tt.wantAbsent {
					assert.NotContains(t, fields, k)
				}
				assert.Regexp(t, `<[^@>]+@example\.com>$`, fields["Maintainer"])
				assert.NotEmpty(t, fields["Description"])

				assert.Equal(t, tt.wantContents, tarListing(t, c.MustExec(t, "dpkg-deb", "--contents", p)))
				for path, content := range tt.wantFileBytes {
					assert.Equal(t, content, debFile(t, c, p, path), "content of %s", path)
				}

				control := tarListing(t, c.MustExec(t, "sh", "-c", `dpkg-deb --ctrl-tarfile "$1" | tar -tvf -`, "sh", p))
				if !tt.wantPostinst {
					assert.NotContains(t, control, "./postinst")
					return
				}
				assert.Equal(t, "-rwxr-xr-x root/root", control["./postinst"])
				assert.Equal(t, tt.deb.Postinst, c.MustExec(t, "dpkg-deb", "--info", p, "postinst"))
			})
		}

		t.Run("one file per package, version and architecture", func(t *testing.T) {
			d := Deb{
				Package: "nvke-fixture-replace", Version: "1.0", Architecture: "all",
				Files: map[string]string{"usr/share/nvke-fixture-replace/v": "old\n"},
			}
			first := c.BuildDeb(t, d)

			d.Files = map[string]string{"usr/share/nvke-fixture-replace/v": "new\n"}
			assert.Equal(t, first, c.BuildDeb(t, d), "the same triple gives the same file")
			assert.Equal(t, "new\n", debFile(t, c, first, "usr/share/nvke-fixture-replace/v"), "the second build replaced it")

			for _, other := range []Deb{
				{Package: "nvke-fixture-replace", Version: "2.0", Architecture: "all"},
				{Package: "nvke-fixture-replace", Version: "1.0", Architecture: "arm64"},
				{Package: "nvke-fixture-replaced", Version: "1.0", Architecture: "all"},
			} {
				other.Files = map[string]string{"usr/share/nvke-fixture-replace/v": "other\n"}
				p := c.BuildDeb(t, other)
				assert.NotEqual(t, first, p, "%s_%s_%s is another file", other.Package, other.Version, other.Architecture)
				assert.Equal(t, "other\n", debFile(t, c, p, "usr/share/nvke-fixture-replace/v"))
			}
			assert.Equal(t, "new\n", debFile(t, c, first, "usr/share/nvke-fixture-replace/v"), "the first stays")
		})
	})
}
