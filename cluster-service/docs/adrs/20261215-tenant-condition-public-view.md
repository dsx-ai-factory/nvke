# Tenant view of cluster conditions

**Status:** proposed
**Date:** 2026-12-15

## Context

The tenant API returns every condition stored on a tenant's cluster, with messages written for diagnosis. They contain backend cluster names, NVKE controller errors, workflow steps and retry counts. Tenants see the service's internal implementation, and the messages don't tell them what to do next. Operators need this detail to diagnose failures. Tenants need messages that explain their cluster's state and the next step: change their spec, wait for an automatic retry, or contact their operator.

The cluster service stores each tenant cluster as an `NVKECluster` resource in Kubernetes. Its reconciler writes two kinds of conditions:

- **Child conditions** record one part of the cluster's state: `ClusterReconciled` and `NodePoolsReconciled` for the reconciler's own work, `ControlPlaneReady`, and the `NVKEController*` conditions copied from the NVKE controller.
- **Summary conditions** combine their children: `Ready` summarizes `Available`, `Synced` and `Deleting`; `Available` summarizes `ControlPlaneReady`; `Synced` summarizes `ClusterReconciled` and `NodePoolsReconciled`. A summary's message repeats its children's messages. `ReleaseSupported` stands alone. Each node pool has a `Ready` that summarizes its own `NVKEController*` conditions.

This record uses two terms:

- The **operator view** is the stored resource: every condition, with its full message. Today operators read it from Kubernetes. The operator API serves catalog resources only, not `NVKECluster`.
- The **tenant view** is what the tenant API returns. Today it is the same as the operator view.

## Decision

We will have the tenant API render a tenant view of conditions for every tenant, on every read. The tenant view is not stored on the resource and has no flag to turn it off. The stored conditions, and the reconciler logic that sets them, do not change.

- **Conditions shown.** The cluster shows `Ready`, `Available`, `Synced`, `Deleting` and `ReleaseSupported`, and each node pool shows `Ready`. Their status and reason are copied from the stored condition of the same name. Every other stored condition is hidden, including any added later.
- **New tenant conditions.** Hiding a stored condition can hide information tenants need. The tenant view can add conditions rendered from the stored ones to carry it, and the same mechanism can extend the tenant view later. One such case: a condition such as `ControlPlaneUpdating` can be added to represent dropped conditions `NVKEControllerControlPlaneUpgrading` and `NVKEControllerCPNodesRecycling`. It would show tenants an update in progress. Each new condition is defined explicitly in the tenant API and proposed in its own request.
- **Messages from a catalog.** Today, a summary condition's message is made of its children's messages. The tenant view builds it the same way, but uses each child's tenant message instead of its stored one. The tenant message comes from a catalog in the tenant API's code. Values in a message, such as a channel name, come only from the tenant's own spec.
- **Opt-in through the catalog.** A child condition gets a specific message only if the catalog lists it, with a test. Anything the catalog doesn't list, including an error added later, gets the condition's generic message. Exposing an error to tenants therefore takes a deliberate catalog entry. How the catalog identifies an error is an open question.

For example, when the release's machine image is missing, the operator view stores:

```yaml
- type: Ready
  status: "False"
  reason: NotReady
  message: |-
    * Synced:
      * ClusterReconciled: get MachineImage "missing-image" for ClusterRelease "test-release": MachineImage.service.nvke.nvidia.com "missing-image" not found
- type: Synced
  status: "False"
  reason: NotSynced
  message: '* ClusterReconciled: get MachineImage "missing-image" for ClusterRelease "test-release": MachineImage.service.nvke.nvidia.com "missing-image" not found'
- type: ClusterReconciled
  status: "False"
  reason: ReconcileFailed
  message: 'get MachineImage "missing-image" for ClusterRelease "test-release": MachineImage.service.nvke.nvidia.com "missing-image" not found'
```

The catalog has an entry for this error on the child condition `ClusterReconciled`, with the tenant message "The release selected from channel `{channel}` can't be used right now. Choose another channel or version, or contact your operator to fix it." `ClusterReconciled` itself is hidden, but `Synced` and `Ready` are built from its tenant message, so the tenant view shows:

```yaml
- type: Ready
  status: "False"
  reason: NotReady
  message: The release selected from channel `stable` can't be used right now. Choose another channel or version, or contact your operator to fix it.
- type: Synced
  status: "False"
  reason: NotSynced
  message: The release selected from channel `stable` can't be used right now. Choose another channel or version, or contact your operator to fix it.
```

If the catalog had no entry for this error on `ClusterReconciled`, both messages would be the generic one: "The cluster's configuration could not be applied. It is retried automatically; contact your operator if this persists."

## Consequences

Tenants see no internal detail, in every deployment. A deployment that serves internal teams can no longer show them the full messages through the tenant API.

An error is hidden from tenants until the catalog lists it. Exposing detail takes deliberate work, and tenants see generic messages for problems the catalog doesn't list yet.

Tenants keep the condition names they use today, so clients that check `Ready` keep working.

## Options considered

- **Render the summary conditions in the tenant API, with catalog messages (chosen):** nothing internal reaches tenants unless the catalog lists it, and the stored conditions are unchanged.
- **Let the deployer choose the view with a flag:** serves internal and external tenants from the same code, but configuration of the tenant API should be designed for all of its behavior at once, not for conditions alone.
- **Store tenant copies of conditions, such as `UserReady`:** the tenant view could read them directly, but presentation would become stored state and operators would see both copies.
- **Rewrite the stored messages for everyone:** one wording for every reader, but operators lose the detail they need.

## Open questions

1. **How the catalog identifies an error:** by the child condition's reason, by its message, or by both.
   - **By reason:** stable, and an entry can't be broken by rewording. But many errors share a reason today, and errors that share a reason can share only one message. Every cluster error is `ReconcileFailed` on `ClusterReconciled`, whether a release channel is missing, a machine image is missing or a network range is invalid. Every node pool's errors share one reason on `NodePoolsReconciled`. The `NVKEController*` conditions use `Reported` or `NotYetReported` in every state. Are we okay with those errors getting one generic message each? For the conditions the cluster service sets itself, `ClusterReconciled` and `NodePoolsReconciled`, we can add specific reasons, but that is extra reconciler work, and automation that checks for `ReconcileFailed` would need to handle the new reasons.
   - **By message:** covers today's errors without changing the reconciler. But error text changes with the code, and a reworded error falls back to the generic message until its entry is updated.
   - **By both:** reasons where they are specific, message patterns elsewhere.

   In every case, an error the catalog doesn't match gets the generic message. That is the opt-in.
2. **Operator view:** the stored resource keeps today's conditions, and the logic that sets them is untouched. Is that confirmed? How do operators read it? Today they read it from Kubernetes; the operator API doesn't serve `NVKECluster`. If operators read clusters through the tenant API, they get the tenant view too. Is that acceptable, or do they need a way to see the operator view there, such as a flag?
3. **New conditions instead of the summary conditions:** the tenant API is not compatible with the Kubernetes API, so the tenant view doesn't need to keep Kubernetes-style or CAPI condition semantics. It could show new conditions chosen for tenants, each defined by rules over the child conditions that set its status and message:

   | Tenant condition | Meaning | Rendered from |
   |---|---|---|
   | `Ready` | The cluster can be used | The conditions below |
   | `ControlPlaneAvailable` | The cluster's API server is running | `ControlPlaneReady` and the NVKE controller's provisioning and deletion conditions |
   | `ConfigurationApplied` | The spec was accepted and applied; False means the tenant may need to act | `ClusterReconciled`, `NodePoolsReconciled` |
   | `Deleting` | The cluster is being deleted | `Deleting` |
   | `ReleaseSupported` | The cluster's release is still supported | `ReleaseSupported` |

   The costs: each status is computed a second time, apart from the reconciler, and tests must keep it in agreement with the stored summaries. Tenants and operators use different names for the same state. Clients that check today's names, such as `Synced`, break. Error detail still needs the catalog. The change is larger, and the names must be settled before release, because renaming them later breaks clients.
