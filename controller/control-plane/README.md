# Adding a kind or controller

This directory keeps the layout of a kubebuilder v4 project, but it lives inside
the `controller` module. The kubebuilder CLI cannot scaffold here: `init` writes
its own `go.mod` and `create api` needs `cmd/main.go`. Instead, generate in a
scratch directory and copy the files you need.

The `cliVersion` in [`PROJECT`](PROJECT) is the kubebuilder version this layout
was generated with. Use the same one (`kubebuilder version`) or accept a small diff.

## Generate and copy

1. Scaffold a project with this repository's import path and license header:

   ```bash
   SRC="$(git rev-parse --show-toplevel)/controller/control-plane"
   TMP="$(mktemp -d)" && cd "$TMP"
   kubebuilder init --domain cluster.x-k8s.io --project-name control-plane \
     --repo github.com/dsx-ai-factory/nvke/controller/control-plane
   cp "$SRC/hack/boilerplate.go.txt" hack/boilerplate.go.txt   # SPDX header, before create api
   ```

2. Add the kind. Use `--resource --controller` for an API with a reconciler, or
   `--resource --controller=false` for types only:

   ```bash
   kubebuilder create api --group controlplane --version v1alpha1 --kind <Kind> \
     --resource --controller --namespaced
   make generate manifests
   ```

3. Copy only the new or changed files into `$SRC`:

   | Scaffold | Copy to |
   |---|---|
   | `api/v1alpha1/<kind>_types.go` | `api/v1alpha1/` |
   | `internal/controller/<kind>_controller.go` | `controllers/` |
   | `internal/controller/<kind>_controller_test.go` | `controllers/` |
   | `internal/controller/suite_test.go` | `controllers/` (first controller only; later kinds share it) |

   Do not copy `go.mod`, `go.sum`, `cmd/`, `Dockerfile`, `Makefile`, `config/default`,
   `config/manager`, `config/rbac`, `config/network-policy`, `config/prometheus`,
   `test/`, `.github/`, `.devcontainer/`, or `.golangci.yml`. `groupversion_info.go`
   already exists; for a new version or group, merge rather than overwrite.

4. Apply the adaptations below, then run `make generate manifests` here so the
   generated files come from this directory's pinned `controller-gen`, not the
   scratch project's.

## Adaptations after copying

These are the only intended differences from kubebuilder output. Keep them small
so the next copy diffs cleanly.

- **Package and paths.** `internal/controller` becomes `controllers`
  (`package controllers`). In `suite_test.go`, the CRD path is
  `filepath.Join("..", "config", "crd", "bases")` and the envtest binary
  directory is `filepath.Join("..", "bin", "k8s")`.
- **External test package.** The test files use `package controllers_test` and
  import the reconciler package (`controllers.NVKEControlPlaneReconciler`), so
  they only use the exported API. Kubebuilder generates them as
  `package controller`.
- **No `TODO(user)` comments.** `godox` fails them in `controller/`. Delete the
  scaffolded ones, or replace with `FIXME:` and a link to a GitHub issue.
- **Scheme registration.** Register types with `runtime.NewSchemeBuilder` and an
  `objectTypes` slice marked `//nolint:gochecknoglobals`, as `groupversion_info.go`
  does, instead of kubebuilder's `scheme.Builder`.
- **RBAC marker.** Narrow `+kubebuilder:rbac` to the verbs the chart actually
  grants, and keep `templates/rbac-capi.yaml` in step. Nothing generates RBAC
  from the markers.
- **Envtest skip guard.** `TestControllers` in `suite_test.go` skips when no
  envtest assets are present, so the controller module's `make test` stays
  hermetic. Keep the guard when copying a fresh `suite_test.go`.
- **Dot-imports.** The Ginkgo and Gomega dot-imports stay as generated;
  `controller/.golangci.yml` excludes `dot-imports` for these test files.
- **Logging.** Generated code uses `logf.FromContext`. The worker never calls
  `ctrl.SetLogger`, so logr output is dropped; use `log/slog` for anything that
  must be visible, as the other reconcilers do.
- **`PROJECT`.** Add the new `resources:` entry by hand. It is a layout record
  here, not a file kubebuilder reads.
