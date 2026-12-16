// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package apt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
	"github.com/dsx-ai-factory/nvke/os-image/internal/runner"
)

// IndexDebs reads every .deb in dir into a Packages stanza: its control data,
// read with dpkg-deb, plus Filename, Size and SHA256.
func IndexDebs(ctx context.Context, run runner.Runner, dir string) ([]string, error) {
	// ReadDir, not Glob: a directory name may hold glob characters.
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, oserr.Wrap(oserr.CodeInputMissing, err, "reading %s", dir)
	}
	var debs []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".deb") {
			debs = append(debs, filepath.Join(dir, e.Name()))
		}
	}
	if len(debs) == 0 {
		return nil, oserr.New(oserr.CodeInputMissing, "no .deb files in %s", dir)
	}
	out := make([]string, 0, len(debs))
	for _, deb := range debs {
		control, err := run.Run(ctx, runner.Cmd{Name: "dpkg-deb", Args: []string{"-f", deb}})
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return nil, oserr.Wrap(oserr.CodeUsage, err, "%s is not a readable deb", deb)
			}
			return nil, oserr.Wrap(oserr.CodeInternal, err, "running dpkg-deb on %s", deb)
		}
		data, err := os.ReadFile(deb)
		if err != nil {
			return nil, oserr.Wrap(oserr.CodeInputMissing, err, "reading %s", deb)
		}
		sum := sha256.Sum256(data)
		out = append(out, fmt.Sprintf("%s\nFilename: ./%s\nSize: %d\nSHA256: %s\n",
			strings.TrimRight(string(control), "\n"), filepath.Base(deb), len(data), hex.EncodeToString(sum[:])))
	}
	return out, nil
}
