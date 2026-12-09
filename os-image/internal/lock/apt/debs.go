// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package apt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	oserr "github.com/dsx-ai-factory/nvke/os-image/internal/errors"
)

// IndexDebs reads every .deb in dir into a Packages stanza: its control data,
// read with dpkg-deb, plus Filename, Size and SHA256.
func IndexDebs(ctx context.Context, dir string) ([]string, error) {
	debs, err := filepath.Glob(filepath.Join(dir, "*.deb"))
	if err != nil {
		return nil, err
	}
	if len(debs) == 0 {
		return nil, oserr.New(oserr.CodeInputMissing, "no .deb files in %s", dir)
	}
	out := make([]string, 0, len(debs))
	for _, deb := range debs {
		control, err := exec.CommandContext(ctx, "dpkg-deb", "-f", deb).Output()
		if err != nil {
			return nil, oserr.Wrap(oserr.CodeInputMissing, err, "reading %s", deb)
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
