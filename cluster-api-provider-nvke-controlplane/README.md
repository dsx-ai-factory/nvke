# NVKE Cluster API control-plane provider

This provider reconciles `NVKEControlPlane`, the Cluster API control-plane
object a `Cluster` references through `spec.controlPlaneRef`.

The M1 skeleton observes the CR and records status. It does not yet act on
spec. The provider imports nothing from the NVKE controller (CWE). Host
operations will later come from a shared `cp-ops` module.

## Layout

| Path | Content |
|---|---|
| `api/v1alpha1/` | `NVKEControlPlane` types and deepcopy |
| `controllers/` | The NVKEControlPlane reconciler |
| `cmd/manager/` | The standalone controller-manager binary |
| `config/` | CRDs, RBAC, and the controller Deployment |
| `Dockerfile` | The standalone provider image |

## Generate

```bash
make generate manifests
make generate-check
```
