# Opt-in public view of tenant conditions

**Status:** proposed
**Date:** 2026-12-15

## Context

The cluster service stores each tenant cluster as an `NVKECluster` resource. Its conditions carry messages written for diagnosis, including backend cluster names, NVKE controller errors, workflow steps and retry counts.

This record uses two terms for what a reader sees:

- The **operator view** is the stored resource: every condition, with its full message. Operators read it directly from Kubernetes, for example with `kubectl`.
- The **tenant view** is what the tenant API returns to tenants. Today it is the same as the operator view.

Operators need this detail to diagnose failures. Tenant-facing messages should explain the cluster's state and what action to take without exposing the service's internal implementation. Deployments serving internal teams may still want the full diagnostic detail in the tenant view.

## Decision

We will add an optional public view to the tenant API. When it is enabled, the tenant view shows only the conditions intended for tenants, with messages written for them. The tenant API applies it after converting the stored resource into a response, so the operator view doesn't change.

The tables below list the conditions stored today, the summary condition each one feeds, and what the public view does with it. The public view also hides any condition added later. Hidden conditions stay stored and visible to operators. Conditions that are kept show their stored status, reason and timestamps; only their message can differ.

**Cluster conditions**

| Condition | Today: summarized into | Public view |
|---|---|---|
| `Ready` | None: the top-level summary of `Available`, `Synced` and `Deleting` | Kept, with a catalog message |
| `Available` | `Ready` | Kept, with a catalog message |
| `Synced` | `Ready` | Kept, with a catalog message |
| `Deleting` | `Ready` | Kept, with its stored message |
| `ReleaseSupported` | None | Kept, with its stored message |
| `ControlPlaneReady` | `Available` | Dropped; its state is already in `Available` and `Ready` |
| `ClusterReconciled` | `Synced` | Dropped; its reason selects the catalog message shown in `Synced` and `Ready` |
| `NodePoolsReconciled` | `Synced` | Dropped; its error lines are mapped into `Synced` and `Ready` |
| `NVKEControllerProvisioned`, `NVKEControllerProvisioning`, `NVKEControllerDeleting` | `ControlPlaneReady` | Dropped; their progress messages are mapped into `Available` and `Ready` |
| `NVKEControllerControlPlaneUpgrading`, `NVKEControllerCPNodesRecycling` | None | Dropped; replaced by `ControlPlaneUpdating` |
| `NVKEControllerUpdateFailed` | None | Dropped, with no replacement |
| `ControlPlaneUpdating` | None | Added (see below) |

**Node-pool conditions**

| Condition | Today: summarized into | Public view |
|---|---|---|
| `Ready` | None: the pool's summary of the three conditions below | Kept, with a catalog message |
| `NVKEControllerProvisioned`, `NVKEControllerProvisioning`, `NVKEControllerDeleting` | `Ready` | Dropped; their progress messages are mapped into the pool's `Ready` |

A node pool's conditions list therefore contains only `Ready`.

A deployer enables the public view for every caller of a tenant API deployment with one flag:

- With no flag, the tenant view is unchanged. This is the default.
- `--public-conditions=hide-unmatched` selects the public view and replaces any message the catalog (described below) has no entry for with a generic message.
- `--public-conditions=expose-unmatched` selects the public view but keeps the original wording of a message the catalog has no entry for. It still removes the parts that point inside the service: the condition names that summary messages put before each line, and the prefixes the cluster service adds to errors, such as the NVKE controller's name for the cluster and the HTTP status.

The tenant API reads `--public-conditions` once at startup and fails to start if the value is unknown. Deployers set it through the tenant API's `tenantAPI.args` value in the Helm chart, the same way as the existing `--field-naming` flag.

A built-in catalog supplies the public messages for the cluster's `Ready`, `Available` and `Synced` and each node pool's `Ready`. Catalog messages avoid internal terminology and explain what the tenant can do to resolve the issue, whether to wait for an automatic retry, or when to contact their administrator or the operator. Any resource names or configuration values included in these messages come only from the tenant's own resource and spec.

We will add a new condition, `ControlPlaneUpdating`, to the public view to report control-plane upgrades and control-plane node replacement. These operations do not affect whether the cluster is `Ready` or `Available`, but tenants still need to see that an update is in progress. This information is currently reported by `NVKEControllerControlPlaneUpgrading` and `NVKEControllerCPNodesRecycling`, both of which are hidden in the public view.

Today, when the reconciler finds a cluster error, it sets `ClusterReconciled` to False with the generic reason `ReconcileFailed` and the error as its message. `Synced` and `Ready` summarize it: they keep their own reasons, `NotSynced` and `NotReady`, and their messages repeat the error under the name of the condition it came from. For a release whose machine image is missing:

```yaml
- type: ClusterReconciled
  status: "False"
  reason: ReconcileFailed
  message: 'get MachineImage "missing-image" for ClusterRelease "test-release": MachineImage.service.nvke.nvidia.com "missing-image" not found'
- type: Synced
  status: "False"
  reason: NotSynced
  message: '* ClusterReconciled: get MachineImage "missing-image" for ClusterRelease "test-release": MachineImage.service.nvke.nvidia.com "missing-image" not found'
- type: Ready
  status: "False"
  reason: NotReady
  message: |-
    * Synced:
      * ClusterReconciled: get MachineImage "missing-image" for ClusterRelease "test-release": MachineImage.service.nvke.nvidia.com "missing-image" not found
```

To replace this error with a tenant-facing message, the public view must recognize which error it is. Matching the error text would be fragile, because the text is built in many places and changes with the code. `ClusterReconciled` is set by the cluster service's own reconciler, so we can change its reason. We will set a specific reason for each kind of error in place of `ReconcileFailed`, such as `ReleaseUnavailable` for this error, `ReleaseChannelNotFound` or `ServiceConfigurationError`. The new reasons exist so that the catalog can find an error's public message by its reason.

The public view reads the reason on `ClusterReconciled`, hides that condition, and shows the catalog message in `Synced` and `Ready` in place of the error. Their status and reasons don't change:

```yaml
- type: Synced
  status: "False"
  reason: NotSynced
  message: The release selected from channel `stable` can't be used right now because of a problem with the channel or the release. Choose another channel or version, or contact your operator to fix it.
```

Operators still see the new reason on `ClusterReconciled`, and the full error in all three conditions.

### Catalog matching

The catalog finds the public message for each kind of source message as follows:

- **Cluster errors found by the cluster service:** by their new reason on `ClusterReconciled`.
- **Node-pool errors:** `NodePoolsReconciled` lists every pool's errors in one message under one reason, so each line is matched by its text. The reconciler will name the pool on every line, so each public message can say which pool it is about.
- **NVKE controller progress messages,** such as provisioning steps: by their exact wording, or by a pattern when the NVKE controller appends retry details.
- **NVKE controller 4xx errors:** by HTTP status and message pattern. Where possible, the cluster service checks the spec itself before calling the NVKE controller, so the tenant gets a specific message; otherwise the catalog shows a message that describes the problem without the NVKE controller's wording. Errors about the control-plane virtual IP (VIP) have no catalog entry, so they follow the flag's setting for messages without an entry.

The [design](../../../docs/design/tenant-condition-public-view.md) has the matching rules and the message catalog.

## Consequences

The response schema stays the same, so clients need no new fields to read the public view.

`ClusterReconciled` will carry new error reasons, such as `ReleaseChannelNotFound`, in place of `ReconcileFailed`. Any automation that checks that condition's reason will need to handle the new reasons.

The catalog must keep up with new errors and changed source text. A missing match either hides the cause behind a generic message or exposes internal text, depending on the fallback setting. Tests for catalog entries must cover the source messages they match.

An external deployment that leaves the flag unset still exposes internal detail.

`ControlPlaneUpdating` reports progress, not failure. The NVKE controller retries failed control-plane updates without recording a failure, so a stuck update looks like one still running.

## Options considered

- **Public view in the tenant API, selected per deployment (chosen):** keeps presentation policy at the tenant API boundary without duplicating stored conditions or removing diagnostics.
- **Add `User*` conditions next to the existing ones:** the reconciler also writes tenant-facing copies, such as `UserReady`, for the public view to show, but operators would see both `Ready` and `UserReady`.
- **Show new public conditions instead of the existing ones:** gives the public view its own vocabulary, but tenants and their tools already rely on `Ready` and `Available`, for example `kubectl wait --for=condition=Ready`.
- **Select the view per request or caller:** lets one deployment serve both audiences, but makes every client or role responsible for selecting the right view.
- **Rewrite stored messages:** gives every reader the same wording, but removes detail operators need.
- **Record errors on each node pool:** allows matching by reason and shows failures on the affected pool, but requires new per-pool status and a larger reconciler change than naming each pool's error lines.
- **Show only control-plane updates caused by the tenant:** limits the progress signal, but requires inferring a cause the NVKE controller does not record. Operator-caused release changes are already visible in `current_release`.
