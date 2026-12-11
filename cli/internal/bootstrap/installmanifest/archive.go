// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var (
	chartPath  = regexp.MustCompile(`^charts/[a-zA-Z0-9][a-zA-Z0-9._-]*\.tgz$`)
	valuesPath = regexp.MustCompile(`^values/[a-zA-Z0-9][a-zA-Z0-9._-]*\.yaml$`)
)

func extract(ctx context.Context, raw []byte, dir string) error {
	input := bytes.NewReader(raw)
	gz, err := gzip.NewReader(input)
	if err != nil {
		return err
	}
	defer gz.Close()
	gz.Multistream(false)
	// Bound the whole inflated stream, including tar headers and padding.
	limited := &io.LimitedReader{R: contextReader{ctx, gz}, N: (256 << 20) + 1}
	tr := tar.NewReader(limited)
	seen := map[string]bool{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(h.Name, "./")
		if h.Typeflag == tar.TypeDir {
			name = strings.TrimSuffix(name, "/")
		}
		if seen[name] || len(seen) >= 4096 {
			return fmt.Errorf("duplicate or excess archive member %q", h.Name)
		}
		seen[name] = true
		switch h.Typeflag {
		case tar.TypeDir:
			if name != "" && name != "." && name != "charts" && name != "values" {
				return fmt.Errorf("unexpected bundle directory %q", h.Name)
			}
			if h.Name == "/" {
				return errors.New("absolute archive root")
			}
		case tar.TypeReg:
			if name != entrypoint && name != "charts.sha256" && !chartPath.MatchString(name) && !valuesPath.MatchString(name) {
				return fmt.Errorf("unsupported bundle file %q", h.Name)
			}
			if !chartPath.MatchString(name) && h.Size > 1<<20 {
				return fmt.Errorf("bundle metadata %q exceeds 1 MiB", name)
			}
			dest := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			_, err = io.CopyN(f, tr, h.Size)
			if err := errors.Join(err, f.Close()); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported type for archive member %q", h.Name)
		}
	}
	// Reading through EOF also verifies gzip's trailer. Tar permits zero padding.
	buf := make([]byte, 32<<10)
	for {
		n, err := limited.Read(buf)
		if len(bytes.Trim(buf[:n], "\x00")) != 0 {
			return errors.New("unexpected data after tar archive")
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
	}
	if limited.N == 0 || input.Len() != 0 {
		return errors.New("oversize or trailing bundle data")
	}
	return ctx.Err()
}
