# NVKE Cluster API control-plane provider

This package owns `NVKEControlPlane`, the Cluster API control-plane object a
`Cluster` references through `spec.controlPlaneRef`.

It lives in the controller module at `controller/cluster-api-control-plane-nvke/`,
named like kubeadm's `cluster-api-control-plane-kubeadm`. Extract it to its own
module once a couple of control-plane host operations run as reconcilers instead
of Temporal workflows.

This scaffold ships an **empty spec** and no reconciler. The `api` package
imports nothing from `controller/internal`.

## Outcome

`make generate manifests` produces a namespaced
`nvkecontrolplanes.controlplane.cluster.x-k8s.io` CRD from the Go types, and
`make generate-check` fails if those generated files drift.

## Testable unit

`go test ./api/v1alpha1` asserts:

- an empty `NVKEControlPlaneSpec` JSON-encodes as `{}`
- the committed CRD YAML names `NVKEControlPlane` and documents **no spec
  properties**

Adding a spec field is expected to fail that CRD assertion until the test is
updated with the feature.

## Layout

| Path | Content |
|---|---|
| `api/v1alpha1/` | `NVKEControlPlane` types and deepcopy |
| `config/crd/` | Generated CRD and kustomize listing |

## Generate

```bash
make generate manifests
make generate-check
make test
```
