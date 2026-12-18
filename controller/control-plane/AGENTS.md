# Agent guide — NVKEControlPlane provider (`controller/control-plane`)

This directory is the Cluster API control-plane provider for NVKE. It lives
**inside the `controller` module**, not in its own module, and keeps the layout
of a kubebuilder v4 project so that anyone who knows kubebuilder can add a kind.
Read the [root AGENTS.md](../../AGENTS.md) and [controller/AGENTS.md](../AGENTS.md)
first; this file covers only what is different here.

## Layout

| Path | Contents | Edit? |
|---|---|---|
| `api/v1alpha1/*_types.go`, `groupversion_info.go` | API types and scheme registration | Yes |
| `api/v1alpha1/zz_generated.deepcopy.go` | controller-gen output | **No — `make generate`** |
| `config/crd/bases/*.yaml` | controller-gen output | **No — `make manifests`** |
| `controllers/*_controller.go` | Reconcilers (kubebuilder's `internal/controller`) | Yes |
| `controllers/suite_test.go`, `*_controller_test.go` | Ginkgo + envtest tests | Yes |
| `PROJECT` | Layout record of what kubebuilder scaffolded | By hand |
| `hack/boilerplate.go.txt` | SPDX header kubebuilder stamps on generated Go files | Rarely |

There is no `cmd/main.go`, `Dockerfile`, `config/default`, or `config/manager`.
The reconciler runs in-process in the worker (`controller/cmd/worker/main.go`)
behind `controllers.clusterApiControlPlane.enabled`. The Helm chart
(`controller/deploy/charts/controller`) grants its RBAC but does not install the
CRD: apply `config/crd/bases/` to the management cluster separately. With the
flag on and the CRD missing, the manager fails to start (the cache for the kind
never syncs) and the pod restarts. The
`+kubebuilder:rbac` markers are documentation: nothing generates RBAC from them.
When you change a marker, edit `templates/rbac-capi.yaml` in the chart to match.

## Commands

```bash
make generate manifests   # deepcopy + CRDs from the Go types
make generate-check       # CI gate: fails if the output is stale
make test                 # unit tests; the Ginkgo suite skips without envtest assets
make test-envtest         # installs setup-envtest and runs the suite against a real API server
```

## Adding a kind or a controller

Follow [README.md](README.md): generate with kubebuilder in a scratch directory,
copy the files, then apply the listed adaptations. Do not hand-write a reconciler
or suite that diverges from kubebuilder's output without a reason, and do not
add adaptations beyond the ones the README lists.

## Verification

From `controller/`:

```bash
make fmt
make lint
make test
(cd control-plane && make generate-check test-envtest)
```
