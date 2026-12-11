// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package installmanifest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// StagedBundles holds the checked roles and their private workspace for the duration of WithStagedBundles.
type StagedBundles struct {
	Directory       string
	Seed            *StagedBundle
	ManagementPlane *StagedBundle
}

// WithStagedBundles downloads all selected roles, verifies their signatures, files and charts,
// and calls use with the staged bundles. It removes the workspace on return.
func (s BundleSource) WithStagedBundles(ctx context.Context, selection Selection, diagnostics io.Writer, use func(StagedBundles) error) (err error) {
	if diagnostics == nil || use == nil {
		return errors.New("bundle preflight requires diagnostics and a staged bundle callback")
	}
	if selection.Seed == nil && selection.ManagementPlane == nil {
		return errors.New("bundle preflight requires at least one selected bundle")
	}
	parent := s.StagingParent
	if parent == "" {
		parent = os.TempDir()
	}
	parent, err = filepath.Abs(parent)
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp(parent, "nvke-bundles-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(root)) }()
	var seedBytes, siteBytes []byte
	if d := selection.Seed; d != nil {
		seedBytes, err = s.download(ctx, *d)
		if err != nil {
			return fmt.Errorf("download seed %s: %w", d.Digest, err)
		}
	}
	if d := selection.ManagementPlane; d != nil {
		siteBytes, err = s.download(ctx, *d)
		if err != nil {
			return fmt.Errorf("download management plane %s: %w", d.Digest, err)
		}
	}
	bundles := StagedBundles{Directory: root}
	if d := selection.Seed; d != nil {
		seed, err := s.stage(ctx, root, "seed", *d, seedBytes, diagnostics)
		if err != nil {
			return fmt.Errorf("stage seed %s: %w", d.Digest, err)
		}
		bundles.Seed = &seed
	}
	if d := selection.ManagementPlane; d != nil {
		mp, err := s.stage(ctx, root, "management-plane", *d, siteBytes, diagnostics)
		if err != nil {
			return fmt.Errorf("stage management plane %s: %w", d.Digest, err)
		}
		bundles.ManagementPlane = &mp
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return use(bundles)
}
