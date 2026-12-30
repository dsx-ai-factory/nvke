// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helmfile_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile"
	"github.com/dsx-ai-factory/nvke/cli/internal/helmfile/helmfiletest"
)

func TestUnpack(t *testing.T) {
	// A producer archives the bundle directory itself, so the root is a member.
	members := append([]helmfiletest.TarMember{{Name: "./", Type: tar.TypeDir}}, helmfiletest.BundleMembers("chart")...)
	// Helmfile passes template text in a plain values file through to the chart.
	members[1].Data += "    values: [values/spire.yaml, values/spire.yaml]\n"
	members = append(members, helmfiletest.TarMember{Name: "values/spire.yaml", Data: "id: \"spiffe://{{ .TrustDomain }}\"\n", Type: tar.TypeReg})
	dir := filepath.Join(t.TempDir(), "bundle")
	releases, err := helmfile.Unpack(t.Context(), helmfiletest.BundleArchive(t, members...), dir)
	require.NoError(t, err)
	require.Equal(t, []string{"postgres"}, releases)
	require.FileExists(t, filepath.Join(dir, helmfile.Entrypoint))
	chart, err := os.ReadFile(filepath.Join(dir, "charts", "postgres.tgz"))
	require.NoError(t, err)
	require.Equal(t, "chart", string(chart))

	_, err = helmfile.Unpack(t.Context(), helmfiletest.BundleArchive(t, members...), dir)
	require.ErrorIs(t, err, os.ErrExist)
	require.FileExists(t, filepath.Join(dir, helmfile.Entrypoint), "a rejected call must keep a directory it did not create")
}

func TestUnpackRejects(t *testing.T) {
	type members = []helmfiletest.TarMember
	// helmfile.yaml is the first member and the chart is the last.
	changeHelmfile := func(change func(string) string) func(members) members {
		return func(m members) members {
			m[0].Data = change(m[0].Data)
			return m
		}
	}
	add := func(extra helmfiletest.TarMember) func(members) members {
		return func(m members) members { return append(m, extra) }
	}
	valid := helmfiletest.BundleArchive(t, helmfiletest.BundleMembers("chart")...)
	for _, tc := range []struct {
		name    string
		members func(members) members
		archive []byte
		want    string
	}{
		{name: "chart mismatch", members: func(m members) members {
			m[len(m)-1].Data = "changed"
			return m
		}, want: "chart digest mismatch"},
		{name: "unlisted release chart", members: changeHelmfile(func(s string) string {
			return strings.ReplaceAll(s, "postgres.tgz", "other.tgz")
		}), want: "checksummed local chart"},
		{name: "release without a namespace", members: changeHelmfile(func(s string) string {
			return strings.ReplaceAll(s, "    namespace: postgres\n", "")
		}), want: "expected a namespace"},
		{name: "remote chart", members: changeHelmfile(func(s string) string {
			return strings.ReplaceAll(s, "./charts/postgres.tgz", "remote/postgres")
		}), want: "checksummed local chart"},
		{name: "nested helmfiles", members: changeHelmfile(func(s string) string {
			return s + "helmfiles: [other.yaml]\n"
		}), want: "field helmfiles"},
		{name: "multiple documents", members: changeHelmfile(func(s string) string {
			return s + "---\n" + s
		}), want: "one Helmfile document"},
		{name: "encoded expression", members: changeHelmfile(func(s string) string {
			return s + "    values: [{label: \"\\u007b\\u007b .Release.Name }}\"}]\n"
		}), want: "literal inline values"},
		{name: "external values", members: changeHelmfile(func(s string) string {
			return s + "    values: [../outside.yaml]\n"
		}), want: "unsupported values path"},
		{name: "vals reference inside a string", members: changeHelmfile(func(s string) string {
			return s + "    values: [{label: \"x ref+exec://id\"}]\n"
		}), want: "literal inline values"},
		{name: "secret vals reference", members: changeHelmfile(func(s string) string {
			return s + "    values: [{label: \"secretref+file:///etc/hosts\"}]\n"
		}), want: "literal inline values"},
		{name: "vals reference in a values file", members: func(m members) members {
			m[0].Data += "    values: [values/extra.yaml]\n"
			return append(m, helmfiletest.TarMember{Name: "values/extra.yaml", Data: "password: ref+exec://id\n", Type: tar.TypeReg})
		}, want: "vals reference"},
		{name: "binary vals reference", members: changeHelmfile(func(s string) string {
			return s + "    values: [{label: !!binary cmVmK2VudjovL0hPTUU=}]\n"
		}), want: "literal inline values"},
		{name: "chart that no release uses", members: add(helmfiletest.TarMember{Name: "charts/unused.tgz", Data: "chart", Type: tar.TypeReg}), want: "chart that no release uses"},
		{name: "values file that no release uses", members: add(helmfiletest.TarMember{Name: "values/unused.yaml", Data: "password: ref+exec://id\n", Type: tar.TypeReg}), want: "values file that no release uses"},
		{name: "unsafe name", members: add(helmfiletest.TarMember{Name: "../outside", Type: tar.TypeReg}), want: "unsupported bundle file"},
		{name: "link", members: add(helmfiletest.TarMember{Name: "values/linked.yaml", Type: tar.TypeSymlink}), want: "unsupported type"},
		{name: "duplicate file", members: add(helmfiletest.TarMember{Name: "charts/postgres.tgz", Data: "other", Type: tar.TypeReg}), want: "duplicate"},
		{name: "unexpected directory", members: add(helmfiletest.TarMember{Name: "templates/", Type: tar.TypeDir}), want: "unexpected bundle directory"},
		{name: "oversize metadata", members: func(members) members {
			return members{{Name: helmfile.Entrypoint, Data: strings.Repeat("a", 1<<20+1), Type: tar.TypeReg}}
		}, want: "exceeds 1 MiB"},
		{name: "sparse chart past the size limit", archive: sparseChartArchive(t, 256<<20+1), want: "exceed 256 MiB"},
		{name: "gzip trailer truncated", archive: valid[:len(valid)-2], want: "unexpected EOF"},
		{name: "second gzip stream", archive: bytes.Join([][]byte{valid, valid}, nil), want: "trailing bundle data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			archive := tc.archive
			if tc.members != nil {
				archive = helmfiletest.BundleArchive(t, tc.members(helmfiletest.BundleMembers("chart"))...)
			}
			dir := filepath.Join(t.TempDir(), "bundle")
			_, err := helmfile.Unpack(t.Context(), archive, dir)
			require.ErrorContains(t, err, tc.want)
			require.NoDirExists(t, dir)
		})
	}
}

// sparseChartArchive returns an archive holding one PAX sparse chart of the given
// logical size, stored as a single hole. archive/tar cannot write sparse members.
func sparseChartArchive(t *testing.T, size int64) []byte {
	t.Helper()
	member := func(name string, typeflag byte, data string) string {
		h := make([]byte, 512)
		copy(h, name)
		copy(h[100:], "0000600\x000000000\x000000000\x00")
		copy(h[124:], fmt.Sprintf("%011o\x0000000000000\x00        ", len(data)))
		h[156] = typeflag
		copy(h[257:], "ustar\x0000")
		var sum int
		for _, c := range h {
			sum += int(c)
		}
		copy(h[148:], fmt.Sprintf("%06o\x00 ", sum))
		return string(h) + data + strings.Repeat("\x00", (512-len(data)%512)%512)
	}
	record := func(key, value string) string {
		body := " " + key + "=" + value + "\n"
		n := len(body) + 1
		for len(strconv.Itoa(n))+len(body) != n {
			n = len(strconv.Itoa(n)) + len(body)
		}
		return strconv.Itoa(n) + body
	}
	records := record("GNU.sparse.major", "1") + record("GNU.sparse.minor", "0") +
		record("GNU.sparse.name", "charts/postgres.tgz") + record("GNU.sparse.realsize", strconv.FormatInt(size, 10))
	// One zero-length data fragment at the end leaves the whole file as a hole.
	sparseMap := fmt.Sprintf("1\n%d\n0\n", size)
	sparseMap += strings.Repeat("\x00", 512-len(sparseMap))
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err := io.WriteString(gz, member("PaxHeaders/postgres.tgz", tar.TypeXHeader, records)+
		member("GNUSparseFile.0/charts/postgres.tgz", tar.TypeReg, sparseMap)+strings.Repeat("\x00", 1024))
	require.NoError(t, err)
	require.NoError(t, gz.Close())
	return buf.Bytes()
}
