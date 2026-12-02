# Management Engine

The management engine is designed to manage NVKE workload clusters through
declarative APIs and reconciliation built on Cluster API (CAPI) conventions.
Its architecture separates user and operator APIs from internal Kubernetes
resources and lifecycle controllers. This module provides the internal resource
types, generated CRDs, and controller-manager runtime.

| Path | Purpose |
| --- | --- |
| `apis/v1` | Resource types and scheme registration |
| `config/crd/bases` | Generated CRDs for every kind, including MachineImage, ClusterRelease and NodeProfile |
| `config/admission` | Admission policies for rules a CRD schema cannot express |
| `cmd` | Connection configuration and manager startup |
| `controllers` | Reconcilers |

## Development

See [API generation](DEVELOPMENT.md) for internal CRDs and generated manifests.
Repository-wide guidance lives in [development conventions](../docs/development.md)
and the [workspace guide](../docs/go-workspace.md).
Run commands below from `management-engine/`.

```sh
make build test lint
make generate manifests # after API or RBAC changes
git diff --exit-code -- apis/v1 config/crd/bases chart # check generated-file drift
make test-controller # controller integration tests (envtest)
make test-integration # HTTP API integration tests (envtest)
make test-update # regenerate test goldens
make chart # regenerate the Helm chart with the pinned Kubebuilder plugin
make chart-check # verify generation and test all Helm installation modes
make chart-assets-check # verify the complete generated chart is current
```

For a drift check, start with a clean working tree before regeneration.
Kustomize manifests and Go markers are the canonical sources. `make manifests`
refreshes state definitions; `make chart` uses Kubebuilder and the packaging
extensions in `hack/chart/` to regenerate the chart.
See [Helm installation](docs/helm-installation.md) for chart values and topology examples.
See the [operator release workflow](docs/runbooks/operator-release-workflow.md) for release
publication, selection and rollout verification.
`make test` includes `test-controller`; the separate command runs that suite alone.

### Tilt provider

Add `management-engine` to the provider list in `controller/tilt_config.json`,
keeping the infrastructure providers you use. For CAPD:

```json
{
  "providers": ["capi_core", "bgp-containers", "capd", "management-engine"]
}
```

After the controller's normal Kind/CAPI setup, run from `management-engine/`:

```sh
make tilt-up
```

Once the APIs are ready, use your Tilt Kind context below (expect 200):

```sh
TOKEN="$(kubectl --context kind-controller-capi -n management-engine-system create token tenant-cluster-viewer \
  --audience=https://tenant.service.tilt.local --duration=10m)"
printf 'header = "Authorization: Bearer %s"\n' "$TOKEN" | curl --fail-with-body --config - \
  http://127.0.0.1:8082/v1/clusters
unset TOKEN
```

## API conventions

Resources can be addressed by name or UID. Canonical lowercase UUIDs are reserved for UIDs

The tenant and operator HTTP APIs default to snake_case. Start either server
with `--field-naming=camelCase` to select camelCase for that entire API.
Helm deployments pass this flag through `tenantAPI.args` or `operatorAPI.args`.
See [HTTP naming configuration](docs/helm-installation.md#http-naming).

The setting covers declared JSON fields, query parameters, selector paths,
error field paths and error codes. Requests must use the selected spelling.
Dictionary keys, other enum values, headers and opaque tokens retain their
values. Kubernetes objects keep their canonical field names.

All types use `service.nvke.nvidia.com/v1`. Future public tenant and operator
APIs should use separately versioned contracts. Do not expose internal structs
directly.

| Resource | Scope | Definition and example |
| --- | --- | --- |
| NVKECluster | Org namespace | [Cluster configuration](apis/v1/nvkecluster_types.go), [sample](config/samples/service_v1_nvkecluster.yaml) |
| MachineImage | Cluster | [Immutable image identity and NICo boot contract](apis/v1/machineimage_types.go) |
| ClusterRelease | Cluster | [Control-plane image and initialization](apis/v1/clusterrelease_types.go) |
| ClusterReleaseChannel | Cluster | [Release catalog](apis/v1/clusterreleasechannel_types.go), [sample](config/samples/service_v1_clusterreleasechannel.yaml) |
| NodeProfile | Cluster | [Worker image and initialization](apis/v1/nodeprofile_types.go) |

| Concern | Contract |
| --- | --- |
| Tenancy | One namespace per org per datastore. Future public APIs must derive org identity from authentication and enforce resource and field authorization. |
| Identity | Immutable client-selected DNS-subdomain names (at most 253 characters); UIDs distinguish recreations. Provider names may have shorter limits. |
| Concurrency | Preserve opaque `resourceVersion` and field ownership. Spec expresses desired state; controllers report progress through status. |
| Conditions | Use `metav1.Condition` with per-condition `observedGeneration` matching the NVKECluster's generation. There is no aggregate `status.observedGeneration`. Missing or stale conditions do not establish readiness. Unknown counts are absent; observed zero counts are explicit. |
| References | Resolve tenant references within the org namespace and pin lifecycle ownership by UID. Release references select operator-published configuration. |
| Node pools | `spec.nodePools` embeds [worker configuration](apis/v1/nodepool_types.go) within NVKECluster; see the [cluster sample](config/samples/service_v1_nvkecluster.yaml). |
| Replicas | `spec.nodePools[].replicas` expresses desired worker count; zero requests zero workers. Rollout policy controls replacement. |
| Deletion | Use deletion timestamps and controller-owned finalizers. |

Schema validation cannot prove reference existence, current UIDs, or caller
privileges. Namespace scoping also requires API authorization and controller RBAC.

