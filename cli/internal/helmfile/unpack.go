// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helmfile

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

const (
	// Entrypoint is the file at the root of a bundle that lists its Helm releases.
	Entrypoint = "helmfile.yaml"

	chartSumsFile    = "charts.sha256"
	maxUnpackedBytes = 256 << 20 // 256 MiB
	maxMembers       = 4096
	maxMetadataBytes = 1 << 20 // 1 MiB
)

var (
	chartPath  = regexp.MustCompile(`^charts/[a-zA-Z0-9][a-zA-Z0-9._-]*\.tgz$`)
	valuesPath = regexp.MustCompile(`^values/[a-zA-Z0-9][a-zA-Z0-9._-]*\.yaml$`)
)

// valsReference marks a value that vals resolves from the host or a remote source.
// It also matches secretref+.
const valsReference = "ref+"

// Unpack extracts a gzip-compressed Helmfile bundle archive into the new private directory dir and returns the name of each release.
// It accepts only the bundle layout and a helmfile.yaml without templates or vals references.
// Every release must name its namespace.
// Every chart must match charts.sha256. Every chart and every values file must be used by a release.
// dir must not exist. Unpack removes it when the bundle is rejected.
func Unpack(ctx context.Context, archive []byte, dir string) (releases []string, err error) {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(dir))
		}
	}()
	if err := extract(ctx, archive, dir); err != nil {
		return nil, err
	}
	config, err := readHelmfileConfig(ctx, dir)
	if err != nil {
		return nil, err
	}
	if err := verifyCharts(ctx, dir, config); err != nil {
		return nil, err
	}
	for _, release := range config.Releases {
		releases = append(releases, release.Name)
	}
	return releases, nil
}

func extract(ctx context.Context, archive []byte, dir string) error {
	input := bytes.NewReader(archive)
	gz, err := gzip.NewReader(input)
	if err != nil {
		return err
	}
	defer gz.Close()
	gz.Multistream(false)
	// Bound the whole inflated stream, including tar headers and padding.
	limited := &io.LimitedReader{R: contextReader{ctx, gz}, N: maxUnpackedBytes + 1}
	tr := tar.NewReader(limited)
	seen := map[string]bool{}
	var written int64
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
		if seen[name] {
			return fmt.Errorf("duplicate archive member %q", h.Name)
		}
		if len(seen) >= maxMembers {
			return fmt.Errorf("archive has more than %d members", maxMembers)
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
			if name != Entrypoint && name != chartSumsFile && !chartPath.MatchString(name) && !valuesPath.MatchString(name) {
				return fmt.Errorf("unsupported bundle file %q", h.Name)
			}
			if !chartPath.MatchString(name) && h.Size > maxMetadataBytes {
				return fmt.Errorf("bundle metadata %q exceeds %d MiB", name, maxMetadataBytes>>20)
			}
			// A sparse member's size counts holes that the inflated stream never carries.
			if h.Size > maxUnpackedBytes-written {
				return fmt.Errorf("bundle files exceed %d MiB", maxUnpackedBytes>>20)
			}
			written += h.Size
			dest := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			_, err = io.CopyN(f, contextReader{ctx, tr}, h.Size)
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

// helmfileConfig holds the fields of helmfile.yaml that a bundle may use. Unknown fields
// are rejected, so every chart a release can reach is checksummed.
type helmfileConfig struct {
	HelmDefaults struct {
		Wait        bool
		WaitForJobs bool `yaml:"waitForJobs"`
		Timeout     int
	} `yaml:"helmDefaults"`
	Releases []struct {
		Name      string
		Namespace string
		Chart     string
		Needs     []string
		Values    []yaml.Node
	}
}

// readHelmfileConfig decodes the bundle's helmfile.yaml. It rejects templates, unknown fields,
// a release without a namespace, values that are not literal and values files that no release uses.
func readHelmfileConfig(ctx context.Context, dir string) (helmfileConfig, error) {
	var config helmfileConfig
	raw, err := os.ReadFile(filepath.Join(dir, Entrypoint))
	if err != nil {
		return config, err
	}
	if bytes.Contains(raw, []byte("{{")) {
		return config, fmt.Errorf("%s must not contain templates", Entrypoint)
	}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil {
		return config, fmt.Errorf("decode %s: %w", Entrypoint, err)
	}
	if err := decoder.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		return config, errors.New("expected one Helmfile document")
	}
	if len(config.Releases) == 0 {
		return config, errors.New("expected at least one Helmfile release")
	}
	valuesFiles := make(map[string]bool)
	for _, release := range config.Releases {
		if err := ctx.Err(); err != nil {
			return config, err
		}
		if dynamicScalar(release.Name) || dynamicScalar(release.Namespace) || slices.ContainsFunc(release.Needs, dynamicScalar) {
			return config, fmt.Errorf("release %q: name, namespace and needs must be literal", release.Name)
		}
		// Helmfile passes the namespace of a release to Helm. Without one, Helm takes it from its environment.
		if release.Namespace == "" {
			return config, fmt.Errorf("release %q: expected a namespace", release.Name)
		}
		if err := verifyReleaseValues(dir, release.Values, valuesFiles); err != nil {
			return config, fmt.Errorf("release %q: %w", release.Name, err)
		}
	}
	bundled, err := os.ReadDir(filepath.Join(dir, "values"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return config, err
	}
	if len(bundled) != len(valuesFiles) {
		return config, errors.New("bundle contains a values file that no release uses")
	}
	return config, nil
}

// verifyCharts checks that every release uses a local chart listed in charts.sha256, that each
// listed chart matches its digest, and that a release uses every listed and every bundled chart.
func verifyCharts(ctx context.Context, dir string, config helmfileConfig) error {
	sums, err := readChartSums(dir)
	if err != nil {
		return err
	}
	used := make(map[string]bool)
	for _, release := range config.Releases {
		path, local := strings.CutPrefix(release.Chart, "./")
		if !local || !chartPath.MatchString(path) || sums[path] == "" {
			return fmt.Errorf("release %q requires a checksummed local chart, got %q", release.Name, release.Chart)
		}
		if used[path] {
			continue
		}
		f, err := os.Open(filepath.Join(dir, path))
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, contextReader{ctx, f})
		if err := errors.Join(err, f.Close()); err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != sums[path] {
			return fmt.Errorf("chart digest mismatch for %s", path)
		}
		used[path] = true
	}
	if len(used) != len(sums) {
		return errors.New("chart checksum list contains unused entries")
	}
	bundled, err := os.ReadDir(filepath.Join(dir, "charts"))
	if err != nil {
		return err
	}
	if len(bundled) != len(used) {
		return errors.New("bundle contains a chart that no release uses")
	}
	return nil
}

// verifyReleaseValues accepts literal inline values and bundled values files without vals references.
// It records each accepted values file in valuesFiles and reads it once.
func verifyReleaseValues(dir string, values []yaml.Node, valuesFiles map[string]bool) error {
	for _, value := range values {
		switch value.Kind {
		case yaml.MappingNode:
			if dynamicValues(&value) {
				return errors.New("expected literal inline values")
			}
		case yaml.ScalarNode:
			if value.ShortTag() != "!!str" || !valuesPath.MatchString(value.Value) {
				return fmt.Errorf("unsupported values path %q", value.Value)
			}
			if valuesFiles[value.Value] {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, value.Value))
			if err != nil {
				return err
			}
			// Helmfile resolves vals references in any values file that contains this marker.
			if bytes.Contains(raw, []byte(valsReference)) {
				return fmt.Errorf("values file %q contains a vals reference", value.Value)
			}
			valuesFiles[value.Value] = true
		default:
			return errors.New("expected inline values or a local YAML file")
		}
	}
	return nil
}

func readChartSums(dir string) (map[string]string, error) {
	raw, err := os.ReadFile(filepath.Join(dir, chartSumsFile))
	if err != nil {
		return nil, err
	}
	sums := make(map[string]string)
	for line := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\n"), "\n") {
		sum, path, ok := strings.Cut(line, "  ")
		if !ok || len(sum) != sha256.Size*2 || !chartPath.MatchString(path) || sums[path] != "" {
			return nil, fmt.Errorf("invalid chart checksum entry %q", line)
		}
		sums[path] = sum
	}
	return sums, nil
}

// dynamicScalar reports a value that Helmfile would template or resolve. Helmfile expands
// fields after YAML decoding, when escapes are literal characters, and vals resolves a
// reference anywhere in a string.
func dynamicScalar(s string) bool {
	return strings.Contains(s, "{{") || strings.Contains(s, valsReference)
}

func dynamicValues(node *yaml.Node) bool {
	// Helmfile decodes a binary scalar to a string before vals reads it.
	if node.ShortTag() == "!!binary" || dynamicScalar(node.Value) {
		return true
	}
	return slices.ContainsFunc(node.Content, dynamicValues)
}

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}
