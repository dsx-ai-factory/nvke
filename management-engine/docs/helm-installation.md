# Install Cluster Service with Helm

The `cluster-service` chart packages Cluster Service and its datastore resources.
The manager and state are enabled by default in the same Kubernetes cluster; tenant
and operator APIs are independently opt-in. An existing NVKE
controller provides the provisioning REST API used by the manager.

| Installation | `state.enabled` | `controller.enabled` | State access |
| --- | --- | --- | --- |
| Combined, default | `true` | `true` | Pod ServiceAccount |
| State only | `true` | `false` | Bind existing manager identities |
| Controller with existing local state | `false` | `true` | Pod ServiceAccount |
| Controller with remote state | `false` | `true` | Existing kubeconfig Secret |

`manager.enabled=false` remains supported to disable the manager. The new
`controller.enabled` switch also gates its ServiceAccount and observability
resources. State-only rendering needs no image or credential configuration.

## Generate manifests

From `management-engine/`, run `make chart` to regenerate the Helm chart from
canonical manifests with the pinned Kubebuilder plugin. Then run
`make chart-check` to stage dependencies and validate every installation mode.
CI runs generation checks to reject stale chart output. These checks use Helm
and the module's pinned Go tools without connecting to a Kubernetes cluster.

For a combined installation:

```sh
helm template cluster-service chart --namespace cluster-service-system -f config/samples/runtime-values.yaml > combined.yaml
```

The sample delivers a development infrastructure template ConfigMap through
`state.configMaps`, a list of objects with `name`, `namespace` and `data`.
Replace the contents with the templates for your provider. Keep this ConfigMap
in an operator-owned namespace on the datastore cluster.
Go template expressions inside those strings remain literal for the manager to
interpret. `manager.infrastructureTemplateConfigMap` names that ConfigMap. The manager
reads it from `manager.infrastructureTemplateNamespace`, which defaults to the
datastore state namespace. All tenants share this template; tenant-local
ConfigMaps are ignored. The state package grants the manager `get` access to
only this ConfigMap. For separate state and runtime releases, set the same
ConfigMap name and namespace in both releases and publish the ConfigMap before
creating clusters. For upgrades, publish the shared template and add its scoped
permission before replacing the manager. Retain tenant-local access until the
old manager is replaced, then remove the old copies and permissions. Coordinate
state and manager upgrades when they use separate releases. When running the
manager directly, set `--infra-template-namespace` alongside
`--infra-template-configmap`.

Set `manager.image.repository` and `manager.image.tag` to a published image,
or use a digest reference as the repository. Set `manager.nvkeController.endpoint`
to the existing provisioning service. If it requires a bearer token, supply
`manager.nvkeController.tokenSecret.name` and `.key`; the chart mounts that key
as `/etc/nvke-controller/auth/token` and sets the corresponding argument. The
Secret must already exist in the runtime namespace. An example credential overlay
is in `config/samples/nvke-controller-values.yaml`.

For DSX, the intended CSC deployment co-locates Cluster Service and its APIs,
the datastore and the existing NVKE controller in the same cluster. This uses
local ServiceAccount access. Split installations remain available for other
deployment needs.
Merge the working template example with site settings:

```sh
helm template cluster-service chart --namespace cluster-service-system -f config/samples/runtime-values.yaml -f config/samples/dsx-values.yaml > dsx.yaml
```

Replace the example registry, image tag, endpoint, template namespace and tenant
namespace with reviewed site inputs. The manager needs network access to the datastore's
Kubernetes API and the configured NVKE controller endpoint. Scrapers need access
to the optional metrics Service. Tenant API integration responsibilities are
summarized below. The chart owns backend, kubeconfig and election namespace
arguments. `manager.args` supplies additional options such as `--namespace`;
if used, that namespace limits tenant requests, independently of the shared
template namespace.

Use Helm's `--create-namespace` during installation, or arrange namespace creation
through the installer; `helm template` sets namespace references but creates
nothing. Tenant namespaces, the shared template namespace and any explicitly
separate state namespace must exist.
The examples demonstrate rendering; live reconciliation is validated separately.

## Tenant and operator APIs

Render all components from one values file:

```sh
helm template cluster-service chart --namespace cluster-service-system -f config/samples/all-components-values.yaml
```

Create `tenant-a` before installation. The sample includes the development
infrastructure templates from the manager example; replace those and all image
inputs with compatible site artifacts. Both APIs are disabled by default, so
existing manager/state values retain their behavior. To install only APIs, set
`controller.enabled=false` and `state.enabled=false`, with existing datastore
schemas and permissions already installed.

Each `tenantAPI` and `operatorAPI` section accepts these settings:

| Values | Purpose |
| --- | --- |
| `enabled` | Install that API's Deployment and Service. |
| `image.repository`, `image.tag`, `image.pullPolicy` | Workload image; a repository containing `@sha256:` uses that digest directly. |
| `replicas`, `resources` | Replica count and container resource requests/limits. |
| `nodeSelector`, `affinity`, `tolerations`, `topologySpreadConstraints` | Pod placement. |
| `livenessProbe`, `readinessProbe` | Probe overrides; defaults come from canonical API manifests. |
| `securityContext`, `podSecurityContext`, `pod.labels`, `pod.annotations` | Container and pod settings. |
| `serviceAccount.create`, `serviceAccount.name` | Create an identity or reference an existing ServiceAccount in the release namespace. |
| `service.port` | Internal Service port, default `8080`, named `http`; targets the container's named `http` port on `8080`. |
| `stateAccess.mode`, `stateAccess.kubeconfigSecret.name`, `.key`, `stateAccess.context` | Local ServiceAccount access or an existing remote kubeconfig reference. |
| `args` | Additional server options, including `--field-naming=snake_case` or `--field-naming=camelCase`. |

Set `tenantAPI.namespace` explicitly. The current tenant server uses this one
namespace for every request through its temporary `--namespace` option; caller
identity-to-tenant routing and caller authentication are not implemented here.
The default probes are `/healthz` and `/readyz`; readiness checks datastore API
discovery, rather than proving every RBAC operation succeeds. Additional `args`
cannot override namespace, listen address or datastore connection settings.

With local state enabled, the chart automatically binds the tenant ServiceAccount
to cluster permissions across tenant namespaces and its read-only catalog role.
It binds the separate operator ServiceAccount to the operator catalog role.
Existing subjects in `state.rbac.tenantAPISubjects` and `operatorAPISubjects` are
preserved.
With `state.enabled=false`, configure those bindings in the state release instead.
`state`-only installations can bind existing API identities without installing API
workloads. Tenant and operator APIs must use distinct ServiceAccounts.

For remote APIs, render `config/samples/remote-apis-values.yaml`. Create each
referenced Secret in the runtime namespace and bind its authenticated identity on
the datastore cluster. The Secret key is mounted read-only at
`/etc/cluster-service/kubeconfig`; `stateAccess.context` optionally selects its
context. The pods disable local ServiceAccount token mounting in remote mode.
Credential issuance, delivery and rotation are external installation inputs.

### HTTP naming

Each API defaults to snake_case. Use its `args` to select camelCase independently:

```yaml
tenantAPI:
  args: [] # defaults to snake_case
operatorAPI:
  args:
    - --field-naming=camelCase
```

The servers accept only `snake_case` and `camelCase` and reject invalid settings
at startup. One format applies to the entire API. Changing it requires updating
clients, and any OpenAPI document supplied to clients must match that format.

Keep the format consistent across all replicas of an API. A rolling update
that changes it can serve both formats until old pods stop. Choose the format
before admitting clients, or coordinate a cutover when changing it.

### API services

For release `cluster-service` with default naming, the Services are
`cluster-service-tenant-api` and `cluster-service-operator-api` in the release
namespace. Names follow the chart's fullname settings with `-tenant-api` and
`-operator-api` suffixes. Selectors include both the API component and Helm release;
each Service targets only its corresponding Deployment. The tenant Service's
named `http` port is the interface for subsequent route integration. Both APIs
currently serve HTTP without caller authentication. Restrict access to trusted
internal callers while the authentication and exposure integration is completed;
the operator API remains internal. The chart's optional metrics NetworkPolicy
selects the manager, so site policy must separately control API ingress and egress.

## Tenant API integration responsibilities

The chart packages the manager, state and independently enabled tenant and operator
APIs. Each API has a separate Deployment, ServiceAccount and internal ClusterIP
Service. The manager also has an optional metrics Service.
The [tenant API registration design](https://docs.google.com/document/d/1sX8NWUMMkxvXnxeamuq0xBt4GnrFiRfueu6maI9d_1I/edit)
describes the planned exposure integration; the detailed operator contract is
tracked in [CLI-129](https://linear.app/nvidia/issue/CLI-129).

| Requirement | Chart / API packaging | Site operator or integration |
| --- | --- | --- |
| Services | Current chart supplies the optional manager metrics Service. CLI-126 supplies separate tenant and operator API Services. | Choose installation namespaces and supply the existing identities and configuration referenced by the workloads. |
| Gateway or proxy | Follow-up exposure packaging adds an optional tenant HTTPRoute and Gateway ingress rule. | Supply a Gateway/listener or configure an existing proxy to target the tenant Service. |
| Request routing | The tenant exposure contract uses `/v1/` paths, forwards the caller's `Authorization` header unchanged, and uses HTTP from the entry point to the tenant Service. | Configure the entry point to honor that contract. |
| TLS, hostname and DNS | Site-specific public names and certificates are supplied through integration settings. | Terminate external TLS and provide the hostname, certificate and DNS record. |
| Network access | The current optional NetworkPolicy admits metrics scrapers. Tenant API ingress rules follow in exposure packaging. | Provide connectivity to the datastore Kubernetes API, NVKE controller and, for authenticated APIs, issuer discovery/JWKS endpoints; allow the entry point to reach the tenant Service. |
| Operator API | API packaging supplies an internal Service; the exposure design publishes no operator route. | Restrict operator access to approved internal callers. |

For DSX OS, the planned site overlay attaches the tenant route to the CSC's
shared HTTPS Gateway, using a hostname such as `cluster-<site>.<suffix>`. DSX OS
integration supplies the site's certificate, DNS record and Gateway settings.
Other operators provide their own Gateway or proxy and the equivalent inputs.
The current DSX values example configures the co-located manager/state deployment;
the tenant entry point is delivered by the follow-up API exposure work.

## Component permissions

Each component uses its own identity for datastore access. Identities are shared
across tenants; no per-tenant ServiceAccounts or dynamically created bindings
are needed.

| Component | Datastore permissions |
| --- | --- |
| Tenant API | Get/create Namespaces; create/get/list/patch/delete NVKEClusters across namespaces; retain the existing public catalog reads. No status or catalog writes, Secret access or RBAC changes. |
| Operator API | Create/get/list/patch/delete the five cluster-scoped catalog kinds. No NVKECluster, Namespace or Secret access. |
| Manager | Watch/read NVKEClusters and catalog kinds; patch cluster finalizers and update/patch status. Delete Namespaces for tenant cleanup. Get only the configured shared template ConfigMap; use Leases and Events in its election namespace. No catalog writes, other Namespace operations or Secret access. |

Kubernetes RBAC grants component permissions; it does not isolate HTTP callers
or enforce namespace labels. The chart packages four fail-closed admission policies
from the [tenant namespace design](https://github.com/dsx-ai-factory/nvke/pull/2399):

- The tenant API may create only namespaces labeled `nvke.nvidia.com/tenant: "true"`,
  excluding `default` and names starting with `kube-`, `nvke-` or `management-`.
- Nobody may add, change or remove that label after namespace creation.
- NVKEClusters may be created or updated only in tenant-labeled namespaces.
- The manager may delete only tenant-labeled namespaces. Other identities' deletes
  are unaffected.

The identity-specific policies use the same subjects as the component RBAC,
including external Users, Groups and ServiceAccounts. Install state policies before
runtime workloads; Argo CD applies policies at wave `-1` and RBAC at the default
wave. Policy enforcement is asynchronous, so verify denied requests before
admitting traffic. With `state.crds.install=false`, the existing state installer
must supply these policies as well as the CRDs.

API caller authorization ([CLI-169](https://linear.app/nvidia/issue/CLI-169)) and
namespace lifecycle logic ([CLI-172](https://linear.app/nvidia/issue/CLI-172))
remain separate work. Admission does not distinguish callers behind the shared
API identity or check that a namespace is empty before the manager deletes it.

For Kustomize, the policy identity lists in `config/admission/policies` target
the shipped development and state identities; `config/dev` adjusts the manager
identity to its local namespace. Patch `componentUsers` and `componentGroups`
when binding different datastore identities or changing their names or namespaces.

Before upgrading existing state, label each existing tenant namespace
`nvke.nvidia.com/tenant: "true"` and verify its name is not reserved. Do this
before installing the label-immutability policy. Leave system and operator
namespaces unlabeled.

For upgrades, replace non-empty `state.rbac.tenantAPIBindings` with
`state.rbac.tenantAPISubjects`, listing each service identity once. The chart
rejects the old configuration rather than silently expanding its permissions
from one namespace to all namespaces. Retire separately managed tenant RoleBindings
after upgrading the state release. This changes datastore permissions; the tenant
server's temporary `--namespace` option still selects its request namespace
until caller-derived routing is deployed.

## Separate installations

Render state on its destination cluster:

```sh
helm template cluster-service-state chart --namespace management-state-system -f config/samples/state-values.yaml > state.yaml
```

The state sample installs all six CRDs for a fresh datastore.

Set `state.rbac.subjects` to the manager's actual identity. Local identities
use a ServiceAccount name and namespace. An authenticated external SPIFFE
identity can use a Kubernetes `User` subject, according to the datastore's
authentication mapping. A SPIFFE URI in a binding does not itself establish trust.
Bindings grant the generated manager permissions and namespace-scoped leader
election permissions. `state.rbac.tenantAPISubjects` and
`state.rbac.operatorAPISubjects` bind the existing API identities to their
cluster-wide roles. These bindings reuse the canonical API roles; enabled local
API workloads add their own subjects. With APIs disabled, empty lists grant no
API permissions.

For a controller in the same cluster, disable state, set
`manager.stateNamespace`, and bind its ServiceAccount in the state release.
No kubeconfig is mounted. State-only releases with an empty subject list render
roles without bindings, so permissions can be supplied independently.

For a controller on another cluster:

```sh
helm template cluster-service chart --namespace cluster-service-system -f config/samples/remote-controller-values.yaml > controller.yaml
```

Create the referenced Secret in the controller's namespace before installation.
Its configured key is mounted as `/etc/management-api/kubeconfig`; its
`current-context` selects the datastore connection. Issuance,
delivery and rotation belong to the identity provisioning workflow. The chart
renders references only. Set an explicit state namespace; install state and its
RBAC first. Kubernetes API access, DNS and network connectivity must work between
the runtime and datastore clusters.

`state.namespace` selects the namespace for state-side election permissions and
defaults to the Helm release namespace. `manager.stateNamespace` selects the
manager's election namespace, defaulting to `state.namespace` or the release
namespace. They must agree in a combined installation. NVKECluster resources
remain in tenant namespaces. Infrastructure templates use the configured shared
namespace; release catalog resources are cluster-scoped.
Any overridden namespace must exist. Rendering validates references and namespace
agreement; external objects and caller permissions require installation checks.

Secure manager metrics use the datastore API for TokenReview and
SubjectAccessReview. Combined local installations grant these permissions when
secure metrics are enabled. A separate state release grants them only when
`state.rbac.metricsAuth=true`; bind the manager identity through
`state.rbac.subjects`. This grants the manager permission to check requests;
the scraper separately needs permission to GET `/metrics`.

The remote example disables metrics and its ServiceMonitor. A runtime-cluster
ServiceAccount token is not automatically valid in the datastore cluster. Before
enabling remote collection, configure a scraper identity accepted by the
datastore and its `/metrics` permission, plus TLS trust and network access.

## NKTP integration

The [NVKE telemetry pipeline](https://github.com/dsx-ai-factory/nvke-telemetry-pipeline/blob/main/docs/components/node_collector.md)
collects pod stdout/stderr and discovers ServiceMonitors. Cluster Service can
render a monitor with `prometheus.enabled=true` when metrics are enabled. For a
co-located deployment, verify the collector identity has GET `/metrics` access
and that the monitor's bearer-token file is available in the collector. The
current monitor uses self-signed TLS unless certificate management is enabled.
Confirm the site's TLS policy and configure the target allocator's access to any
referenced certificate Secrets before enabling collection.

When the chart's network policy is enabled, it admits scrapers from namespaces
labeled `metrics: enabled`; the NKTP namespace must match that rule or the site
must provide equivalent access. Logs need no chart-specific exporter.
Validate monitor discovery, authentication, TLS and successful scraping with the
telemetry team before enabling site collection. Remote collection also needs
the datastore identity configuration described above.

## CRD ownership, upgrades and retention

Version `0.2.0` renames the development chart to `cluster-service`, with default
release `cluster-service` in namespace `cluster-service-system`. To upgrade an
existing development release in place, keep its release name and namespace and
set `nameOverride: management-engine` to preserve resource names and selectors.
With `make helm-deploy`, retain `HELM_RELEASE=management-engine` and
`HELM_NAMESPACE=management-engine-system`, and include
`--set nameOverride=management-engine` in `HELM_EXTRA_ARGS` alongside the required
configuration. `fullnameOverride` alone does not preserve selectors. Using the
new defaults creates a separate release rather than upgrading the old one.

Chart version `0.2.0` changes the default from remote manager-only to combined
local installation. Existing remote users must explicitly set `state.enabled=false`
and configure `manager.stateAccess`, including their Secret and namespace.
Remove manually supplied kubeconfig, context, election-namespace, backend and
infrastructure-template arguments and their credential volumes; use the named
chart inputs instead.

Version `0.3.0` adds opt-in API workloads, with no change to the default component
selection. For development integration, pin the NVKE Git commit containing the
chart and use manager and API images built from that same commit, pinned by digest. This pairs
state schemas, permissions and runtime arguments from one source revision.
Chart version `0.2.0` alone does not identify a compatible manager image. Record
the source commit and image digest in the site configuration. Cross-revision compatibility
needs separate validation; artifact publication is a separate delivery step.
The example image tags are placeholders for those reviewed installation inputs.
For published packages and their matching image references, see the
[publication guide](artifact-publication.md).

The chart owns every schema in `config/crd/bases`: NVKECluster, ControlPlaneClass
and ClusterReleaseChannel, and also MachineImage, ClusterRelease and
NodeProfile. `state.crds.install=false` delegates all of them to an existing
installer. Their canonical files live in `config/crd/bases`; canonical manager
RBAC lives in `config/rbac`. `make chart` packages generated copies for Helm.
Kustomize consumes the canonical files directly. Wait for CRD establishment
before creating release records.

The chart also installs the admission policies in `config/admission`, under the
same `state.crds.install` setting and with the same retention. After a new
install, the API server can take up to a minute to start enforcing a policy
whose `paramKind` is one of these CRDs, and until then it rejects every request
that policy matches.

`state.enabled=false` disables this chart's schemas and state RBAC/configuration
together. `make manifests` regenerates canonical definitions, and `make chart`
updates Helm output.

Reapplying the same pinned chart revision and values to the same Helm release
name and namespace updates the existing objects rather than creating a second
installation. The render checks verify that repeated generation is deterministic.

CRDs are rendered as Helm resources with `helm.sh/resource-policy: keep`.
Helm applies their schemas on upgrades and retains them on uninstall or when
state is disabled. Retaining CRDs preserves their custom resources; review
schema compatibility and back up state before an upgrade. A rollback does not
undo data migrations. Retained objects still carry their former Helm ownership
metadata, so transferring them to another release requires an explicit migration.

The chart does not create or delete its release namespace. State RBAC and
bootstrap ConfigMaps are removed with the state release; retained tenant
resources therefore remain but cannot be managed until access and configuration
are restored. Do not delete a state namespace or CRD as routine cleanup: that
can delete tenant resources. Moving state between clusters requires a separate
data migration; changing chart switches does not move it.

Created with AI assistance
