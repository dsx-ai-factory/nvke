// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package helmfiletest builds Helmfile bundle archives for tests.
package helmfiletest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/stretchr/testify/require"
)

// TarMember is one entry of a bundle archive. Type is a tar type flag.
type TarMember struct {
	Name string
	Data string
	Type byte
}

// BundleMembers returns the entries of a valid bundle with one release.
// helmfile.yaml is first. The chart archive, holding chart, is last.
func BundleMembers(chart string) []TarMember {
	return []TarMember{
		{"helmfile.yaml", "releases:\n  - name: postgres\n    namespace: postgres\n    chart: ./charts/postgres.tgz\n", tar.TypeReg},
		{"charts.sha256", digest.FromString(chart).Encoded() + "  charts/postgres.tgz\n", tar.TypeReg},
		{"charts/", "", tar.TypeDir},
		{"./charts/postgres.tgz", chart, tar.TypeReg},
	}
}

// BundleArchive returns members as a gzip-compressed tar archive.
func BundleArchive(t testing.TB, members ...TarMember) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	w := tar.NewWriter(gz)
	for _, m := range members {
		require.NoError(t, w.WriteHeader(&tar.Header{Name: m.Name, Typeflag: m.Type, Mode: 0o644, Size: int64(len(m.Data))}))
		_, err := io.WriteString(w, m.Data)
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	require.NoError(t, gz.Close())
	return buf.Bytes()
}
