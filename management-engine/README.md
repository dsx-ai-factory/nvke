# Service Layer
The service layer is designed to manage NVKE workload clusters through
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
make generate-check # verify generated API files without rewriting them
make test-controller # controller integration tests (envtest)
make chart # regenerate the Helm chart with the pinned Kubebuilder plugin
make chart-check # verify generation and test all Helm installation modes
make chart-assets-check # verify the complete generated chart is current
```

`make generate-check` compares generated API files with the current sources.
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

From the module directory, `make tilt-up` starts the CAPD Kind cluster, lab Keycloak, and Tilt. `make tilt-down` stops them. Users, tokens, and issuer wiring are in [Lab Keycloak](hack/keycloak/README.md).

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

### OpenAPI reference

Each API generates its contract at startup using its `--field-naming` and
`--auth-config` settings and serves the cached YAML at `/openapi.yaml`.
This endpoint is accessible without a token, following the shared authentication
middleware's conventions. If generation fails, the server logs the error and
continues serving the API. The documentation endpoint returns 503 until a
corrected build is deployed. Health and readiness checks do not depend on it.

The checked-in [tenant](openapi/tenant.openapi.yaml) and
[operator](openapi/operator.openapi.yaml) contracts use snake_case and require
bearer authentication. The served contract omits that requirement when
authentication is disabled.

```sh
make generate        # regenerate CRDs, public types and specs in the configured format
make generate-check  # check deepcopy methods, CRDs, RBAC, public types, registrations and specs
make lint-openapi    # use the repository's OpenAPI lint rules
```

`OPENAPI_FIELD_NAMING` defaults to `snake_case` and applies to both
`make generate` and `make generate-check`. Generating another format
replaces the same two YAML files:

```sh
make generate OPENAPI_FIELD_NAMING=camelCase
make generate-check OPENAPI_FIELD_NAMING=camelCase
```

For a fork that defaults to camelCase, set `OPENAPI_FIELD_NAMING ?= camelCase`
in the Makefile and configure both servers with
`--field-naming=camelCase`. Generation and drift checks then use that default.
The generation setting controls the files, while the server flag controls the
running API.

The command and server share a generator that uses registrations, public
projections and CRD schemas. The specs preserve standard validation and
describe additional server rules in prose. Kubernetes CEL expressions stay
in the CRDs. The existing handlers and datastore continue to validate requests.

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
| Tenancy | One namespace per org per datastore, named `tenant-` plus the tenant ID. The ID must be a lowercase DNS label of at most 56 characters; any other ID is refused. Public APIs must derive org identity from authentication and enforce resource and field authorization. |
| Identity | Immutable client-selected DNS-subdomain names (at most 253 characters). UIDs distinguish recreations. Provider names may have shorter limits. |
| Concurrency | Preserve opaque `resourceVersion` and field ownership. Spec expresses desired state; controllers report progress through status. |
| Conditions | Use `metav1.Condition` with per-condition `observedGeneration` matching the NVKECluster's generation. Aggregate `status.observedGeneration` records the revision processed without error. Missing or stale conditions do not establish readiness. Unknown counts are absent. Observed zero counts are explicit. |
| References | Resolve tenant references within the org namespace and pin lifecycle ownership by UID. Release references select operator-published configuration. |
| Node pools | `spec.nodePools` embeds [worker configuration](apis/v1/nodepool_types.go) within NVKECluster. See the [cluster sample](config/samples/service_v1_nvkecluster.yaml). |
| Replicas | `spec.nodePools[].replicas` expresses desired worker count; zero requests zero workers. Rollout policy controls replacement. |
| Deletion | Use deletion timestamps and controller-owned finalizers. |

Schema validation cannot prove reference existence, current UIDs, or caller
privileges. Namespace scoping also requires API authorization and controller RBAC.

