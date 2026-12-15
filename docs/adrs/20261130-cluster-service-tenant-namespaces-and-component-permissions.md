# Cluster Service tenant namespaces and component permissions

**Status:** proposed
**Date:** 2026-11-30

## Context

The Cluster Service runs two stateless HTTP APIs, tenant-api for tenants and operator-api for operators, and the Cluster Service controller, which turns `NVKECluster` objects into clusters through CWE. All three services create, read, update, and delete resources such as `NVKECluster` in a datastore cluster, the state store. Depending on the deployment model, that is either a separate cluster or the same cluster these services run in.

[Configuration-driven JWT authentication](20261106-configuration-driven-jwt-authentication.md) settles how an API verifies a caller's token, and `[auth/authz](../../auth/authz)` with the `localbundle` backend settles authorization policy. This record settles where the tenant comes from and how the state store keeps tenants apart.

## Decision

tenant-api and operator-api accepts a request only with a verified token, take the tenant from a claim in that token, and keep that tenant's objects in the namespace `tenant-<tenant ID>`. Static RBAC and admission policies hold that boundary in the state store.

### 1. The tenant is a token claim; NVKE keeps no per-tenant identity configuration

tenant-api trusts a limited set of operator-supplied issuers, listed in its `AuthenticationConfiguration`. For each issuer the operator names the claim that holds the tenant, and that value is the tenant ID. NVKE configures nothing per tenant: no issuer, IdP, client or mapping of its own. Federating customer IdPs and assigning tenant IDs are the operator's responsibility.

Every trusted issuer must meet this contract:

- The tenant claim is a single string.
- Its value is the canonical tenant ID: immutable, and never reused for another tenant.
- Each tenant ID is unique across the trusted issuers.
- The operator tenant ID is issued only to operators.
- Tokens carry the audience configured for the API they call. tenant-api and operator-api are configured with different audiences, so a token for one is refused by the other.

Request paths, bodies and headers never set the tenant. An operator is a caller whose tenant equals the configured operator tenant, from an issuer marked `operators: true` on the AuthenticationConfiguration. Only the operator can configure such an issuer.

### 2. One namespace per tenant, kept until a grace period after its last cluster

- The namespace is named `tenant-` plus the tenant ID and carries the labels `nvke.nvidia.com/tenant: "true"` and `nvke.nvidia.com/tenant-id` set to the tenant ID.
- tenant-api creates it on the tenant's first resource create. Today that resource is a cluster, through `createCluster`. A resource type added later is created in the same namespace, and creates the namespace when it is the tenant's first resource. Reads never create one, and tenant-api never updates or deletes one.
- When a tenant's last cluster is deleted, the Cluster Service controller deletes its namespace after an operator-configured grace period, 24 hours by default. A resource create before the period ends reuses the namespace. A grace period of zero deletes it immediately.
- Reserved tenant IDs are refused: anything starting `kube-`, `nvke-` or `management-`, and `default`.
- Downstream of the API services, the namespace is the source of the tenant. The controller and everything downstream read it from the object's namespace, never from a token.



### 3. Components act as themselves, with static cluster-wide RBAC

Objects in the state store change in two ways. A request to tenant-api or operator-api changes them for a caller. The Cluster Service controller also changes them on its own during reconciliation, with no request in progress. Either way, the component acts on the store with its own workload identity. A caller's token stops at the API. There is no impersonation, and no caller token reaches the store. 

Before tenant-api reads or writes a resource, it authenticates the caller, checks that the resource belongs to the tenant in the token, and authorizes the call. It does the read or write only when all three pass, and refuses the request otherwise. The store sees only that API's identity, so its RBAC and admission policies cannot make the tenant check. Similarly, for the operator-api, requests are authenticated, checked if the token is vended by an issuer with `operator: true`, checked if they have authorization to carry out the request. Only after that, the operator-api carries out the request with its own identity.

We will grant each component one ClusterRole and ClusterRoleBinding for the resources it uses, including namespaced ones such as `nvkeclusters`. The only namespaced exception is the controller's template ConfigMaps: those are read through a Role and RoleBinding in the operator namespace. Nothing is created per tenant except the namespace.


| Identity                   | Granted                                                                                                                                            | Never granted                                                   |
| -------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------- | --------------------------------------------------------------- |
| tenant-api                 | namespaces: get, create · `nvkeclusters`: full lifecycle · catalog kinds: read                                                                     | Secrets, ConfigMaps, namespace update or delete, catalog writes |
| operator-api               | Catalog kinds: full lifecycle                                                                                                                      | `nvkeclusters`, Secrets, namespaces                             |
| Cluster Service controller | `nvkeclusters`: read, watch, patch, status · catalog kinds: read · ConfigMaps: read, in the operator namespace, for templates · namespaces: delete | Secrets, namespace create                                       |




### 4. Admission policies hold the tenant boundary

Cluster-wide RBAC lets tenant-api create any namespace and write `NVKECluster` objects in any namespace, and lets the controller delete any namespace. Four ValidatingAdmissionPolicies, each with `failurePolicy: Fail`, ship in the same chart and close that gap:

1. tenant-api may create only namespaces named `tenant-<tenant ID>` that carry `nvke.nvidia.com/tenant: "true"` and `nvke.nvidia.com/tenant-id` set to that tenant ID.
2. Nobody may add, change or remove either tenant label after a namespace is created.
3. `NVKECluster` objects may be created or updated only in namespaces that carry the tenant label, by any writer.
4. The controller may delete only namespaces that carry the tenant label. Deletes by any other identity are unaffected.

```mermaid
flowchart LR
    alice[Tenant caller] -- JWT, tenant claim = acme --> api[tenant-api]
    api -- tenant-api workload identity --> vap[Admission policies]
    vap --> ns[namespace tenant-acme]
    ctrl[Cluster Service controller] -- controller workload identity, tenant = name without prefix --> ns
```





## Consequences

Onboarding a tenant needs no NVKE change; its first resource create makes its namespace, and the controller removes it once the grace period after its last cluster has passed. In return, NVKE trusts its issuers fully. An issuer that emits a wrong or reused tenant ID hands that caller another tenant's namespace and clusters. The issuer contract is the control, so the operator must confirm an issuer meets it before trusting that issuer.

Keeping one tenant out of another's resources is the check in tenant-api and operator-api. The admission policies keep the namespace label and the controller's deletes inside that boundary. A missing RoleBinding fails closed; a missing admission policy fails open.

The admission policies proposed here forbid adding or editing either tenant label for everyone, so any manual edit to them needs a temporary pause of the admission policy.

## Options considered

**Where the tenant comes from**

- **Per-tenant issuers or IdPs configured in NVKE:** each tenant could bring its own IdP, but NVKE becomes the federation point, its configuration grows with every tenant, onboarding needs an NVKE change, and one bad entry could vouch for any tenant.
- **Tenant in the request path, header or body:** easy to route, but any caller can name any tenant, so it still needs checking against the token.
- **Tenant looked up per request from a tenant registry:** one source of truth, but a runtime dependency on every request.

**How tenants are kept apart in the store**

- **Namespaces pre-created at tenant onboarding:** tenant-api would not need to create namespaces, but NVKE needs a namespace to place `NVKECluster` objects in anyway, and it has no tenant onboarding event to hook.
- **One shared namespace, tenant as a label or field:** nothing to create, but isolation rests on every query filtering correctly, nothing in the store enforces it, and cluster names collide across tenants.
- **Namespace named by the tenant ID alone:** the name matches the ID, but it can collide with a reserved name that is not reserved yet.
- **Delete the namespace as soon as the last cluster is gone:** nothing lingers, but a tenant used for QA recreates the namespace on every cycle.
- **A nightly reaper:** every empty tenant namespace is deleted within a few minutes to a few hours, so the operator cannot set a longer wait.

**Identity at the state store**

- **Impersonate the caller:** the audit log would name the person, but tenant-api must be allowed to impersonate them, and the store then authorizes the call as that tenant, so its RBAC grows with every tenant.
- **Forward the caller's token to the store:** the store would have to trust every tenant issuer and map its claims, so its trust would grow with every issuer NVKE adds.

