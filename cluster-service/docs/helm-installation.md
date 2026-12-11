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

From `cluster-service/`, run `make chart` to regenerate the Helm chart from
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
The example puts it in the manager's operator-owned `cluster-service-system`
namespace. Replace its contents with templates for your provider. Go template
expressions inside those strings remain literal for the manager to interpret.
`manager.infrastructureTemplateConfigMap` names that ConfigMap; the manager reads
it from its pod namespace. When reusing state, publish it on the datastore before
creating tenant clusters.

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

Replace the example registry, image tag, endpoint and installation namespaces with
reviewed site inputs. The manager needs network access to the datastore's
Kubernetes API and the configured NVKE controller endpoint. Scrapers need access
to the optional metrics Service. Tenant API integration responsibilities are
summarized below. The chart owns backend, kubeconfig and election namespace
arguments. `manager.args` supplies additional runtime options.

The installer creates the runtime namespace and any separate state namespace.
The chart templates do not create namespaces. The tenant API creates tenant
namespaces on the first authorized resource create; operators do not pre-create
them through Helm.
The examples demonstrate rendering; live reconciliation is validated separately.

## Tenant and operator APIs

Render all components from one values file:

```sh
helm template cluster-service chart --namespace cluster-service-system -f config/samples/all-components-values.yaml
```

The sample publishes development infrastructure templates in the operator-owned
`cluster-service-system` namespace used by the manager; replace those and all image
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
| `auth.configMap.name`, `auth.secret.name`, `auth.mountPath` | Mount an auth bundle and set authentication and authorization arguments; optional. |
| `args` | Additional server options, including `--field-naming=snake_case` or `--field-naming=camelCase`. |
| `extraVolumes`, `extraVolumeMounts` | Mount site configuration, including the authentication and authorization files below. |

With caller authorization enabled, the tenant API derives `tenant-<tenant ID>`
from the verified caller and creates that labeled namespace on the first cluster
create. With `--authz-dir` unset, it uses the temporary `default-tenant` namespace,
with tenant ID label `default-tenant`. Neither API accepts `--namespace`.

The chart grants the tenant API **server's ServiceAccount** Namespace creation,
NVKECluster lifecycle and catalog-read permissions. The manager reconciles those
clusters and has tenant-namespace deletion permission, not creation permission.
The operator API identity has catalog permissions. Existing external subjects in
`state.rbac.tenantAPISubjects` and `operatorAPISubjects` are preserved.
The default probes are `/healthz` and `/readyz`; readiness checks datastore API
discovery, rather than proving every RBAC operation succeeds. Additional `args`
cannot override listen address or datastore connection settings.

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
named `http` port is the route backend. Both APIs serve HTTP internally; enable
caller authentication before exposing them beyond trusted callers. The optional
tenant route adds API ingress policies, while site policy controls other ingress
and egress. The operator API remains internal.

## API authentication and authorization

Both APIs default to authentication and authorization off. To enable both,
reference an operator-supplied ConfigMap or Secret in the release
namespace:

```yaml
tenantAPI:
  auth:
    configMap:
      name: tenant-authentication
    mountPath: /etc/cluster-service-auth # default
```

Only the name is required. Set `secret.name` instead of `configMap.name` to mount
a Secret; the two are mutually exclusive. The source must contain
`authentication.yaml`,
`authorization.yaml`, `roles.json` and `policies.cedar`.

The chart mounts the source read-only, sets `--auth-config` to
`mountPath/authentication.yaml`, and sets `--authz-dir` to `mountPath`. It creates
neither ConfigMap nor Secret.
Adapt the [tenant bundle](../config/auth/tenant) for your issuer, audience, tenant
claim and group mappings. The equivalent `operatorAPI.auth` settings use the
[operator bundle](../config/auth/operator) and a distinct API audience. The API
validates the files at startup; restart it after authentication changes.

In `authorization.yaml`, an issuer may map verified claims to its tenant ID
with CEL instead of a direct `claim` or `fixed` tenant:

```yaml
issuers:
  starfleet:
    tenant:
      expression: '"nca-" + claims.nan'
```

The expression must produce the canonical tenant ID shared with downstream
services. It does not grant roles or operator access. `claim`, `fixed` and
`expression` are mutually exclusive. Expressions cannot read request inputs,
`aud` or `nonce`. Invalid expressions reject bundle loading; missing claims,
invalid results and evaluation-limit failures deny the request, including global
operations. Existing claim and fixed mappings are unchanged. Expressions are
limited to 4,096 characters and 1,000 CEL cost units per evaluation.

A ConfigMap is sufficient for public trust settings and policy. Use a Secret
when your deployment manages those files that way. The helper uses the filenames
above. For a different authentication filename, separate directories or other
layouts, leave both source names unset and supply `args`,
`extraVolumes` and `extraVolumeMounts` directly. External TLS remains the Gateway's
responsibility.

The [JWT authentication](../../docs/adrs/20261106-configuration-driven-jwt-authentication.md)
and [authorization](../../docs/adrs/20261106-pluggable-authorization.md) ADRs define
these configuration contracts.

## Tenant API integration responsibilities

The chart packages the manager, state and independently enabled tenant and operator
APIs. Each API has a separate Deployment, ServiceAccount and internal ClusterIP
Service. The manager also has an optional metrics Service.
The [tenant API registration design](https://docs.google.com/document/d/1sX8NWUMMkxvXnxeamuq0xBt4GnrFiRfueu6maI9d_1I/edit)
describes the exposure integration. The chart provides the optional
[tenant route](#tenant-gateway-route); the detailed operator contract is tracked
in [CLI-129](https://linear.app/nvidia/issue/CLI-129).

| Requirement | Chart / API packaging | Site operator or integration |
| --- | --- | --- |
| Services | Current chart supplies the optional manager metrics Service. CLI-126 supplies separate tenant and operator API Services. | Choose installation namespaces and supply the existing identities and configuration referenced by the workloads. |
| Gateway or proxy | Optional tenant HTTPRoute and API ingress policies; see [Tenant Gateway route](#tenant-gateway-route). | Supply a Gateway/listener or configure an existing proxy to target the tenant Service. |
| Request routing | The tenant exposure contract uses `/v1/` paths, forwards the caller's `Authorization` header unchanged, and uses HTTP from the entry point to the tenant Service. | Configure the entry point to honor that contract. |
| TLS, hostname and DNS | Site-specific public names and certificates are supplied through integration settings. | Terminate external TLS and provide the hostname, certificate and DNS record. |
| Network access | The current optional NetworkPolicy admits metrics scrapers. Route enablement adds tenant Gateway ingress and operator isolation policies. | Provide connectivity to the datastore Kubernetes API, NVKE controller and, for authenticated APIs, issuer discovery/JWKS endpoints; allow the entry point to reach the tenant Service. |
| Operator API | API packaging supplies an internal Service; the exposure design publishes no operator route. | Restrict operator access to approved internal callers. |

For DSX OS, the planned site overlay attaches the tenant route to the CSC's
shared HTTPS Gateway, using a hostname such as `cluster-<site>.<suffix>`. DSX OS
integration supplies the site's certificate, DNS record and Gateway settings.
Other operators provide their own Gateway or proxy and the equivalent inputs.
The current DSX values example configures the co-located manager/state deployment;
DSX site wiring for the tenant route (Gateway, certificate and DNS) follows in
[CLI-131](https://linear.app/nvidia/issue/CLI-131) through
[CLI-133](https://linear.app/nvidia/issue/CLI-133).

## Tenant admission safeguards

The chart installs four fail-closed admission policies alongside component RBAC:

- Tenant API namespace creation requires `tenant-<tenant ID>` and labels
  `nvke.nvidia.com/tenant: "true"` and `nvke.nvidia.com/tenant-id: <tenant ID>`.
  Tenant IDs cannot be `default` or start with `kube-`, `nvke-` or `management-`.
  The temporary authorization-disabled exception permits only `default-tenant` with both tenant
  labels and tenant ID `default-tenant`; it does not relax other name checks.
- Neither tenant label may be added, changed or removed after namespace creation.
- NVKECluster creates and updates require a tenant-labeled namespace. Deleting
  clusters may remove finalizers with an unchanged spec, including in an unlabeled
  namespace, so cleanup can finish.
- The manager may delete only tenant-labeled namespaces. Its Namespace-delete
  permission is delivered with this guard; the guard does not check emptiness.

Policy identities come from the same local ServiceAccount or external User/Group
subjects as the RBAC bindings. These policies constrain component permissions;
they do not replace caller authentication and authorization in the tenant API.
Authentication and authorization default to off; configure them before admitting
untrusted callers. Kustomize users must patch the policy identity lists when
changing the shipped datastore identities.

For a fresh installation, let the API create tenant namespaces with their labels.
Before adding policies to an existing installation, an administrator must label
any tenant namespaces being retained. Leave system and operator namespaces
unlabeled. The finalizer exception permits cleanup of old objects in unlabeled
namespaces; it does not migrate them into an authenticated tenant's namespace.
For a staged rollout, install policies before broader RBAC and verify enforcement before admitting
traffic: Helm and Argo CD application is not atomic, and policy activation is
asynchronous. With `state.crds.install=false`, the state installer must provide
these policies too.

If a policy blocks recovery, a datastore administrator can pause its GitOps
reconciliation, remove the affected ValidatingAdmissionPolicyBinding, repair the
namespace, and restore the reviewed binding before resuming reconciliation.
Restarting the APIs does not disable retained policies.

## Tenant Gateway route

Enable `tenantAPI.route` to expose `/v1/` through an existing Gateway. The route
and API ingress policies are off by default. Adapt and render the sample:

```sh
helm template cluster-service chart --namespace cluster-service-system -f config/samples/tenant-route-values.yaml
```

| Value | Purpose |
| --- | --- |
| `tenantAPI.route.hostname` | Tenant API DNS hostname. |
| `tenantAPI.route.parentRef.name`, `.namespace`, `.sectionName` | Existing Gateway and HTTPS listener. |
| `tenantAPI.networkPolicy.gatewayNamespace` | Gateway pod namespace, which may differ from the Gateway object's namespace. |
| `tenantAPI.networkPolicy.gatewayPodSelector` | Required label map selecting Gateway data-plane pods within that namespace. |
| `operatorAPI.networkPolicy.allowedNamespaces` | Allowed internal operator API client namespaces; defaults to none and must exclude the Gateway namespace. |

Configure [API authentication and authorization](#api-authentication-and-authorization)
before enabling the route. Route-enabled `tenantAPI.args` require `--flag=value`
form. Supply `tenantAPI.auth.configMap.name`, `tenantAPI.auth.secret.name` or
both `--auth-config` and `--authz-dir` manually. Helm requires exactly one
nonempty value for each when the route is enabled; authentication alone does not
separate tenants.

The site supplies Gateway API CRDs/controller, DNS, TLS and a listener whose
`allowedRoutes` admits the release namespace. The Gateway forwards the original
path and Authorization header to the tenant Service over HTTP. Health endpoints
and `/openapi.yaml` have no route.

With an enforcing CNI, tenant API ingress requires both the Gateway namespace and
pod labels to match. Operator API ingress permits explicitly allowed namespaces.
They leave egress unchanged; other NetworkPolicies can add access.

### Verify the route

For a non-DSX Gateway test, install the state/RBAC and admission policies. Adapt
`config/auth/tenant` for your issuer, audience, tenant claim and group mappings,
then create the sample's ConfigMap in the release namespace:

```sh
kubectl -n cluster-service-system create configmap tenant-authentication \
  --from-file=config/auth/tenant
```

Install the chart with the adapted
[sample values](../config/samples/tenant-route-values.yaml). The tenant API creates
tenant namespaces from caller identities.

```sh
kubectl -n cluster-service-system get httproute cluster-service-tenant-api -o yaml
curl -i "https://${TENANT_API_HOST:?}/v1/clusters"
curl -i -H "Authorization: Bearer ${TENANT_TOKEN:?}" "https://${TENANT_API_HOST:?}/v1/clusters"
curl -i "https://${TENANT_API_HOST:?}/healthz"
curl -i "https://${TENANT_API_HOST:?}/readyz"
```

Confirm `Accepted=True` and `ResolvedRefs=True`, `401` without a token, `200` with
an authorized token, and no health route. Check that the route targets only the
tenant Service and, from a Gateway-namespace pod, that the operator Service is
unreachable. Record the Gateway/CNI versions, values and results.

## Separate installations

Render state on its destination cluster:

```sh
helm template cluster-service-state chart --namespace cluster-service-state-system -f config/samples/state-values.yaml > state.yaml
```

The state sample installs all six CRDs for a fresh datastore.

Set `state.rbac.subjects` to the manager's actual identity. Local identities
use a ServiceAccount name and namespace. An authenticated external SPIFFE
identity can use a Kubernetes `User` subject, according to the datastore's
authentication mapping. A SPIFFE URI in a binding does not itself establish trust.
Bindings grant the generated manager permissions and namespace-scoped leader
election permissions. `state.rbac.tenantAPISubjects` and
`state.rbac.operatorAPISubjects` bind existing API identities to the canonical
API ClusterRoles. Enabled local API workloads add their own ServiceAccounts.
With APIs disabled, empty lists grant no API permissions.

For a controller in the same cluster, disable state, set
`manager.stateNamespace`, and bind its ServiceAccount in the state release.
No kubeconfig is mounted. State-only releases with an empty subject list render
roles without bindings, so permissions can be supplied independently.

For a controller on another cluster:

```sh
helm template cluster-service chart --namespace cluster-service-system -f config/samples/remote-controller-values.yaml > controller.yaml
```

Create the referenced Secret in the controller's namespace before installation.
Its configured key is mounted as `/etc/cluster-service/kubeconfig`. Its
`current-context` selects the datastore connection. Issuance,
delivery and rotation belong to the identity provisioning workflow. The chart
renders references only. Set an explicit state namespace; install state and its
RBAC first. Kubernetes API access, DNS and network connectivity must work between
the runtime and datastore clusters.

`state.namespace` selects the namespace for state-side election permissions and
defaults to the Helm release namespace. `manager.stateNamespace` selects the
manager's election namespace, defaulting to `state.namespace` or the release
namespace. They must agree in a combined installation. Tenant requests use
API-managed tenant namespaces. Infrastructure templates stay in the operator-owned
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
