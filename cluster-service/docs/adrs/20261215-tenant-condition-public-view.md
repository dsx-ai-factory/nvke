# Opt-in public view of tenant conditions

**Status:** proposed
**Date:** 2026-12-15

## Context

The tenant API returns every condition stored on an `NVKECluster`, including messages containing backend cluster names, NVKE controller errors, workflow steps and retry counts.

Operators need this detail to diagnose failures. Tenant-facing messages should explain the cluster's state and what action to take without exposing the service's internal implementation. Deployments serving internal teams may still want the full diagnostic detail.

## Decision

We will add an optional public view that filters conditions and renders messages for tenants. The deployer enables this view for all callers of a tenant API deployment; the API applies it after converting the stored resource into a response. Operators continue to see all stored conditions and their full diagnostic messages, even when the public view is enabled for tenants.

- With no flag, the tenant API returns today's view. This is the default.
- `--public-conditions=hide-unmatched` selects the public view and replaces unmatched messages with a generic message.
- `--public-conditions=expose-unmatched` selects the public view but keeps the original wording of messages without a matching catalog entry.

  Note: Unmatched messages have their summary condition prefixes and cluster-service error wrappers removed, including the backend cluster name and HTTP status prefix. The underlying message is unchanged.

The flag follows `--field-naming`: it is parsed at startup, rejects unknown values, and is set through `tenantAPI.args` in Helm.

The public view keeps `Ready`, `Available`, `Synced`, `Deleting` and `ReleaseSupported` on the cluster, and `Ready` on node pools. Every other stored condition, including one added later, is hidden. Retained conditions keep their status, reason and timestamps; only the messages of `Ready`, `Available` and `Synced` change.

A built-in catalog supplies public messages for the cluster's `Ready`, `Available` and `Synced` and each node pool's `Ready`. Catalog messages avoid internal terminology and explain what the tenant can do to resolve the issue, whether to wait for an automatic retry, or when to contact their administrator or the operator. Any resource names or configuration values included in these messages come only from the tenant's own resource and spec.

We will add a new condition, `ControlPlaneUpdating`, to the public view to report control-plane upgrades and control-plane node replacement. These operations do not affect whether the cluster is `Ready` or `Available`, but tenants still need to see that an update is in progress. This information is currently reported by `NVKEControllerControlPlaneUpgrading` and `NVKEControllerCPNodesRecycling`, both of which are hidden in the public view.

We will have the reconciler set a specific reason on `ClusterReconciled` in place of `ReconcileFailed`, such as `ReleaseChannelNotFound` or `ServiceConfigurationError`, so the public view can find a cluster error's catalog message by reason instead of matching its text. The error still appears in the cluster's `Synced` and `Ready`, which keep their own reasons; only their message differs between the two views.

### Catalog matching

- **Cluster-service cluster errors:** are matched by their new reason on `ClusterReconciled`.
- **Node-pool errors:** are mapped one line at a time, with the reconciler naming the pool on every line.
- **NVKE controller progress messages:** are matched by phrase.
- **NVKE controller 4xx errors:** are handled by status and message pattern, with validation in the cluster service where possible and masking otherwise. Errors that need a control-plane virtual IP (VIP) show the NVKE controller's text, without the wrapper and the HTTP prefix, until the infrastructure no longer needs a VIP.

The [design](../../../docs/design/tenant-condition-public-view.md) has the matching rules and the message catalog.

## Consequences

The response schema stays the same, so clients need no new fields to read the public view.

Operators will see more specific error reasons on `ClusterReconciled`, such as `ReleaseChannelNotFound` instead of `ReconcileFailed`. Any automation that checks that condition for `reason == ReconcileFailed` will need to handle the new reasons.

The catalog must keep up with new errors and changed source text. A missing match either hides the cause behind a generic message or exposes internal text, depending on the fallback setting. Tests for catalog entries must cover the source messages they match.

An external deployment that leaves the flag unset still exposes internal detail.

`ControlPlaneUpdating` reports progress, not failure. The NVKE controller retries failed control-plane updates without recording a failure, so a stuck update looks like one still running.

## Options considered

- **Public view after projection, selected per deployment (chosen):** keeps presentation policy at the tenant API boundary without duplicating stored conditions or removing diagnostics.
- **Add `User*` conditions next to the existing ones:** the reconciler also writes tenant-facing copies, such as `UserReady`, which the public view shows and the internal view appends, but operators would see both `Ready` and `UserReady`.
- **Show new public conditions instead of the existing ones:** gives the public view its own vocabulary, but tenants and their tools already rely on `Ready` and `Available`, for example `kubectl wait --for=condition=Ready`.
- **Select the view per request or caller:** lets one deployment serve both audiences, but makes every client or role responsible for selecting the right view.
- **Rewrite stored messages:** gives every reader the same wording, but removes detail operators need.
- **Record errors on each node pool:** allows matching by reason and shows failures on the affected pool, but requires new per-pool status and a larger reconciler change than naming each pool's error lines.
- **Show only control-plane updates caused by the tenant:** limits the progress signal, but requires inferring a cause the NVKE controller does not record. Operator-caused release changes are already visible in `current_release`.
