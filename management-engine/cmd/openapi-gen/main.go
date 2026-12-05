// SPDX-License-Identifier: Apache-2.0

// Command openapi-gen derives public API contracts from registrations and CRD schemas.

package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/dsx-ai-factory/nvke/management-engine/pkg/publicapi"
	"github.com/dsx-ai-factory/nvke/management-engine/pkg/resource"
)

func main() {
	checkOnly := flag.Bool("check", false, "check generated specs without writing them")
	fieldNaming := flag.String("field-naming", resource.SnakeCase.String(), "HTTP naming format: snake_case or camelCase")
	flag.Parse()
	naming, err := resource.ParseNaming(*fieldNaming)
	if err == nil {
		err = generate(".", naming, *checkOnly)
	}
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func generate(root string, naming resource.Naming, checkOnly bool) error {
	schemas := os.DirFS(filepath.Join(root, "config/crd"))
	for _, surface := range []publicapi.Surface{publicapi.Tenant(), publicapi.Operator()} {
		data, err := publicapi.OpenAPI(schemas, surface, naming, true)
		if err != nil {
			return err
		}
		path := filepath.Join(root, "openapi", surface.Name+".openapi.yaml")
		if checkOnly {
			existing, err := os.ReadFile(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("read %s: %w", path, err)
			}
			if err != nil || !bytes.Equal(existing, data) {
				return fmt.Errorf("%s is stale for %s, run make generate OPENAPI_FIELD_NAMING=%s", path, naming, naming)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return err
		}
	}
	return nil
}
