# Public view of tenant conditions: design

> **Status:** proposal. The decision is recorded in [cluster-service/docs/adrs/20261215-tenant-condition-public-view.md](../../cluster-service/docs/adrs/20261215-tenant-condition-public-view.md), also proposed.

## Summary

The tenant API currently returns `NVKECluster` conditions with diagnostic messages that can expose internal service names, errors and workflow details. Tenants need messages that explain their cluster's state and what they can do to resolve a problem.

This design adds an optional public view, enabled per tenant API deployment. Before returning a response, the API keeps only the conditions intended for tenants and uses a built-in message catalog to explain problems without internal terminology, including when to wait or contact an administrator or operator. The public view also includes a new condition, `ControlPlaneUpdating`, so tenants can see control-plane upgrades and control-plane node replacement in progress. The existing view remains the default, and operators retain access to all stored conditions and their full diagnostic messages.

## Background

### The conditions today

The tenant API currently returns the summary conditions and their underlying source conditions:

| Conditions shown today | Resource | Treatment in the public view |
|---|---|---|
| `Ready`, `Available`, `Synced`, `Deleting`, `ReleaseSupported` | Cluster | Retained |
| `Ready` | Node pool | Retained |
| `ControlPlaneReady` | Cluster | Hidden; its readiness information remains in `Available` and `Ready` |
| `ClusterReconciled`, `NodePoolsReconciled` | Cluster | Hidden; their errors are rendered through `Synced` and `Ready` |
| `NVKEControllerProvisioned`, `NVKEControllerProvisioning`, `NVKEControllerDeleting` | Cluster and node pool | Hidden; their status and progress messages feed the retained summary conditions |
| `NVKEControllerControlPlaneUpgrading`, `NVKEControllerCPNodesRecycling` | Cluster | Hidden; update progress is reported through the new `ControlPlaneUpdating` condition |
| `NVKEControllerUpdateFailed` | Cluster | Hidden, with no replacement condition |

The cluster's `Ready` summarizes `Available`, `Synced` and the negative-polarity `Deleting` condition. `Available` summarizes `ControlPlaneReady`, which uses `NVKEControllerProvisioned`, `NVKEControllerProvisioning` and `NVKEControllerDeleting`. `Synced` summarizes `ClusterReconciled` and `NodePoolsReconciled`. Each node pool's `Ready` uses that pool's three provisioning and deletion conditions. `ReleaseSupported` is independent of these summaries.

`NVKEControllerControlPlaneUpgrading`, `NVKEControllerCPNodesRecycling` and `NVKEControllerUpdateFailed` do not feed any readiness summary. All hidden conditions remain stored and available to operators; they are removed only from the public API response.

A summary's message lists each problem under the names of the conditions it came from:

```
* Synced:
  * ClusterReconciled: get MachineImage "missing-image" for ClusterRelease "test-release": MachineImage.service.nvke.nvidia.com "missing-image" not found
```

## Goals

- Provide a public view of condition messages for tenants without exposing the service's internal implementation details.
- Give tenants enough information to understand and diagnose issues with their cluster and identify the appropriate next step: change their configuration, wait for an automatic retry, or contact their administrator or the operator.
- Preserve the diagnostic information available to operators in the internal view, including the underlying conditions and how their problems are aggregated into summaries.
- Preserve the meaning of the conditions shown to tenants and the existing logic that determines their status. Rewording messages or hiding source conditions must not change what the summaries report about the cluster.

## Non-goals

- Changing when a condition is True or False, or adding conditions with new meanings. `ControlPlaneUpdating` only carries the hidden control-plane update conditions into the public view.
- Adding information the stored conditions don't contain. The public view only selects conditions and rewords their messages.
- Changing the condition schema or the condition types clients depend on.
- Adding validation rules the NVKE controller doesn't already enforce.
- Letting deployments, operators or tenants supply custom messages that replace the catalog's wording.

## Selecting the view

One flag on the tenant API selects the view for the whole deployment:

| Flag | View | Message with no catalog entry |
|---|---|---|
| Not set (default) | Today's view, unchanged | Not applicable |
| `--public-conditions=hide-unmatched` | Public view | Replaced with a generic message |
| `--public-conditions=expose-unmatched` | Public view | Shown as it is, without internal layers (see [Unmatched messages](#unmatched-messages)) |

The flag follows `--field-naming`: it is parsed at startup into the server configuration, an unknown value stops the server, and Helm sets it through `tenantAPI.args`:

```yaml
tenantAPI:
  args:
    - --public-conditions=hide-unmatched
```

Choose the value by how much of the service's internal workings the deployment's tenants may see. Leave it unset when they may see everything. Use `expose-unmatched` when they should get the public view but may still see internal details in messages the catalog doesn't cover. Use `hide-unmatched` when they must see no internal details.

Only the tenant API takes the flag. The operator API serves release, control-plane class and node-profile resources only, not `NVKECluster`.

## Response rendering

```
stored NVKECluster ──project──► response                          (flag not set)
                       │
                       └──► public view ──► response              (flag set)
                              1. keep the allowed conditions
                              2. replace their messages from the catalog
                              3. add ControlPlaneUpdating
```

### Conditions and fields

| Resource | Retained stored conditions | Added condition |
|---|---|---|
| Cluster | `Ready`, `Available`, `Synced`, `Deleting`, `ReleaseSupported` | `ControlPlaneUpdating` |
| Node pool | `Ready` | None |

Every other stored condition is hidden, including one added later. The OpenAPI schema is unchanged: conditions retain `type`, `status`, `reason`, `message`, `lastTransitionTime` and `observedGeneration`.

### Summary messages and reasons

`Ready`, `Available` and `Synced` on the cluster and `Ready` on node pools get catalog messages. `Deleting` and `ReleaseSupported` keep their existing tenant-facing messages.

For each summary condition:

1. Split its stored message into individual problems, retaining the source condition for catalog lookup.
2. Map each problem to public wording and remove the summary's condition-name prefixes.
3. Join the results, writing identical rendered lines only once. Errors from different node pools remain separate because each line names its pool.

Every retained condition keeps its stored reason, so a summary's reason is the same in both views, such as `NotReady` or `NotSynced`. Only the message changes:

```yaml
- type: Ready
  status: "False"
  reason: NotReady
  message: |-
    Release channel stable does not exist. Choose a channel from /v1/cluster-release-channels.
    Node pool workers: node profile gpu-large does not exist. Choose a profile from /v1/node-profiles.
```

The public view uses the reconciler's new reasons on `ClusterReconciled` (see [Cluster errors: by reason](#cluster-errors-by-reason)) only to find the catalog entry. It doesn't show them, because it hides `ClusterReconciled`.

## Catalog matching

The source condition determines how a message is matched. NVKE controller 4xx errors are handled separately by status and message pattern; see [NVKE controller 4xx errors](#nvke-controller-4xx-errors).

### Cluster errors: by reason

The reconciler will set a specific reason on `ClusterReconciled` in place of `ReconcileFailed`, such as `ReleaseChannelNotFound`, `ServiceConfigurationError` or `TemporaryError`. The catalog then looks up a cluster error by its reason instead of matching its text, so each reason has one public message. An error the tenant fixes gets its own reason and a specific message. Errors only an operator can fix may share a reason and a generic message. Operators see the new reason and the full message on `ClusterReconciled`. The public view hides `ClusterReconciled` and shows the catalog message in the cluster's `Synced` and `Ready`.

### Node-pool errors: by text, one line at a time

`NodePoolsReconciled` puts every pool's errors in one message under one reason, so the catalog can't match them by reason. Instead, the public view splits the message into lines, matches each line by its text, and starts each result with "Node pool `{nodePool}`:". `NodePoolsReconciled` is hidden, so the mapped lines appear in the cluster's `Synced` and `Ready`.

Today only a pool's first error line names the pool. The reconciler will name the pool on every line, which operators see too.

The pool names, node-profile names and label or taint keys in a line are shown only if they match the tenant's spec. Otherwise the line gets the generic message.

### NVKE controller progress text: by phrase

The NVKE controller sends text only, so the catalog matches its fixed phrases. When a step is retried, the NVKE controller adds attempt counts, elapsed time or the last error to the text, so those messages are matched by a pattern instead.

### Entry structure and wording

Each entry holds:

- the source condition and the match key: a reason, a phrase or a pattern;
- the message template;
- who can fix the problem;
- whether it is retried automatically.

The last two decide how the message ends, so the tenant knows whether to change their spec, ask someone, or wait:

| Who can fix it | Message ends with |
|---|---|
| The tenant | The field and what to change |
| The tenant's administrator, for example when less capacity is available than requested | "Contact your administrator to …" |
| The operator, retried automatically, for example a broken release or template | "It is retried automatically. If it doesn't resolve, contact your operator for support." |
| The operator, not retried, for example a failed deletion | "Contact your operator for support." |
| No one: a temporary problem | The fixed message "A temporary internal server error occurred. It is retried automatically. If it doesn't resolve, contact your operator for support." |

Where it isn't clear who can fix a problem, "Contact your operator for support." is acceptable.

**Placeholders** take values only from the tenant's resource: `metadata.name` and spec values such as a node-pool name, channel, version or control-plane class. The one exception is `ControlPlaneUpdating`, whose `{version}` is the cluster's resolved Kubernetes version. Placeholders never take values from the matched text, except node-pool names, node-profile names and label or taint keys, which are used only if they match the tenant's spec. A rendered message never contains a backend cluster name. The tenant's own `{version}` is echoed back as they wrote it.

**Field names** in messages use the deployment's `--field-naming`, so a message says `release.channel.version` or the camelCase form to match the API the tenant calls.

**Release names are never shown.** The tenant channel endpoint lists versions, not ClusterRelease names, so a message about a broken release names the channel and version instead.

**Catalog endpoints.** A message about a name that doesn't exist points the tenant to the endpoint that lists valid names: `/v1/cluster-release-channels`, `/v1/control-plane-classes` or `/v1/node-profiles`.

### Unmatched messages

A message that no entry matches depends on the flag:

- **`hide-unmatched`:** a generic message for the operation, such as "The cluster could not be updated. Contact your operator for support." It never shows internal wording, but hides the cause until an entry is added.
- **`expose-unmatched`:** the message as it is, without the internal layers in front of it:
  - the condition names a summary adds, such as `* Synced:` and `* ClusterReconciled:`;
  - for an NVKE controller error, the reconciler's wrapping, such as `update nvke controller cluster "<name>":`, which names the backend cluster;
  - the `NVKE controller request returned HTTP <code>:` prefix.

  The NVKE controller's own text is unchanged and may still contain internal details.

NVKE controller 4xx errors don't reach this fallback, except those that need a control-plane virtual IP (VIP) (see [NVKE controller 4xx errors](#nvke-controller-4xx-errors)).

## ControlPlaneUpdating

The public view hides `NVKEControllerControlPlaneUpgrading` and `NVKEControllerCPNodesRecycling`, and neither is an input to `Ready` or `Available`. Without a replacement, a tenant can't see that a control-plane update is running or that it finished.

| Property | Behavior |
|---|---|
| Resource | Cluster |
| True when | Either source condition is True |
| False when | Both are False or absent |
| Reason and message when True | `UpgradingControlPlane` with "Upgrading the control plane to Kubernetes `{version}`." while the Kubernetes version changes, with `{version}` from the cluster's resolved release; otherwise `ReplacingControlPlaneNodes` with "Replacing the control-plane nodes." |
| Reason when False | `NoUpdateInProgress`, with no message |
| Effect on `Ready` and `Available` | None |

The condition does not distinguish tenant-initiated updates from operator-initiated ones. Its messages describe the operation without attributing a cause.

It shows progress, not failure. The NVKE controller retries a failed control-plane update without limit and never records a failure, so a stuck update looks like one still running (existing behavior).

## NVKE controller 4xx errors

Each known 4xx error is handled in one of these ways:

| Way | When it applies | Where the tenant sees it | Public view |
|---|---|---|---|
| CRD validation | The input breaks an existing CRD rule; this design adds none (see [Open questions](#open-questions)) | The create or update response | Not involved: the error is shown as it is |
| Reconciler validation | The input can be checked against other objects before calling the NVKE controller; the reconciler records a terminal error and stops retrying | `Synced` and `Ready` | Mapped through the catalog |
| Catalog mapping | Only the NVKE controller can detect the error, from its own state | `Synced` and `Ready` | Mapped through the catalog, without the reconciler's wrapper and the HTTP prefix |
| Unmatched-message setting | The error needs a control-plane VIP, until the infrastructure no longer needs one | `Synced` and `Ready` | No catalog entry: a generic message with `hide-unmatched`, or the NVKE controller's text without the reconciler's wrapper and the HTTP prefix with `expose-unmatched` |

The next table records each case.

| Error | Handling |
|---|---|
| Pod or service range size, private ranges, overlap | Masked: "Cluster network: the `{pod or service}` range must have a prefix length from /12 to /23 for pods, or from /12 to /24 for services.", "Cluster network: the `{pod or service}` range must be within 10.0.0.0/8, 172.16.0.0/12 or 192.168.0.0/16." or "Cluster network: the pod and service ranges must not overlap." |
| Pod range too small for the control-plane class or a node pool's replicas, including a class change | Reconciler check before calling the NVKE controller: `PodRangeTooSmall` on the cluster, or a node-pool line |
| Kubernetes downgrade, or skipping a minor version | Release resolution skips versions below the current one and more than one minor above it |
| Cluster plus node-pool name too long | Masked: "Node pool `{nodePool}`: the name is too long for this cluster. Choose a shorter node-pool name." |
| Reserved label or taint domains | Masked: "Node pool `{nodePool}`: label or taint key `{key}` uses a reserved domain. Choose another key." |
| ClusterRelease Kubernetes version with a suffix (operator side) | Masked: "The release selected from channel `{channel}` can't be used right now: it doesn't specify a valid Kubernetes version. Choose another channel or version, or contact your operator to fix this release." |
| A change while an operator operation holds the cluster (409) | Masked: "The change can't be applied yet because maintenance is in progress on this cluster. It is retried automatically. If it doesn't resolve, contact your operator for support." The reconciler waits instead of calling while the NVKE controller reports an update in progress |
| Upgrade blocked by node pools on an older version | Masked: "The upgrade can't be applied because some node pools run a Kubernetes version that is too old. Contact your operator for support." |
| An upgrade already in progress | Masked: "An upgrade is already in progress. The new version is applied after it finishes. It is retried automatically. If it doesn't resolve, contact your operator for support." |
| Errors that need a control-plane VIP: more than one control-plane replica, a Kubernetes upgrade, or replacing control-plane nodes | No catalog entry, so the unmatched-message setting applies: a generic message with `hide-unmatched`, or the NVKE controller's text without the reconciler's wrapping and the HTTP prefix with `expose-unmatched`. Entries may be added once the infrastructure no longer needs a VIP |

Other 4xx errors can't be reached through the cluster service: it never sends the fields involved, or it checks first. Any that do arrive, and any 5xx, timeout or unreadable response, get the temporary-error message.

## Message catalog

The tables define messages that need public wording. The progress messages explicitly listed as unchanged are approved pass-through matches; all other unmatched messages follow [the configured fallback](#unmatched-messages). Healthy conditions have no message.

### NVKE controller progress on the cluster

| Message today | Public message |
|---|---|
| `Condition not yet reported`, or `NotYetReported` | Cluster status is not available yet |
| `Reported` with an empty message | By condition: "Cluster is provisioning", "Cluster is not yet provisioned" or "Cluster is being deleted" |
| `Configuring kube-vip on initial node` | Configuring the control-plane endpoint on the first control-plane node |
| `Installing kube-local DNS` | Installing cluster DNS |
| `Canceling provision workflow` | Stopping in-progress provisioning |
| `Deleting etcd encryption key secret` | Cleaning up cluster resources |
| `<step> (… attempts have failed so far, … elapsed) -- retrying` | Cluster provisioning is in progress. A step failed and is being retried. (Deletion: "Cluster deletion is in progress. …") |
| `<step> (…) -- last error: <text>` | Cluster provisioning is taking longer than expected. It is retried automatically. If it doesn't resolve, contact your operator for support. (Deletion likewise) |
| `Workflow failed: <text>` on deletion | Cluster deletion failed. Contact your operator for support. |

Unchanged messages:

- "Not yet provisioned"
- "Starting provisioning"
- "Waiting for a control plane node to be ready to join"
- "Labeling system namespaces for Pod Security Admission"
- "Initializing Kubernetes control plane"
- "Installing cluster networking"
- "Cluster deletion is pending"
- "Tearing down node pools"
- "Waiting for node pools to be deleted"
- "Tearing down control-plane nodes"
- "Waiting for control-plane nodes to be deleted"

### Cluster errors

| Error | Message today | New reason on `ClusterReconciled` | Public message |
|---|---|---|---|
| Not reported yet | `Condition not yet reported` | None: the condition is missing | Cluster configuration has not been processed yet |
| Infrastructure template missing, empty or invalid | `get infrastructure template ConfigMap %s: …`, `infrastructure template ConfigMap %s must contain non-empty data.clusterTmpl` (or `nodepoolTmpl`, `controlplaneTmpl`), `parse clusterTmpl: …`, `resolve control-plane update: parse controlplaneTmpl: …` | `ServiceConfigurationError` | The cluster can't be configured because of a service configuration problem. It is retried automatically. If it doesn't resolve, contact your operator for support. |
| Requested channel version doesn't parse | `parse requested channel version %q: …` | `InvalidReleaseVersion` | Release version `{version}` is not a valid version. Set `release.channel.version` to a version such as 1.36, or leave it empty to follow the channel. |
| Release channel not found | `get ClusterReleaseChannel %q: … not found` | `ReleaseChannelNotFound` | Release channel `{channel}` does not exist. Choose a channel from `/v1/cluster-release-channels`. |
| No release in the channel qualifies for the version | `channel %q has no valid releases for version %q` | `ReleaseNotAvailable` | Release channel `{channel}` has no available release for version `{version}`. Choose another version or channel, or contact your operator. |
| Channel's version list misconfigured | `parse channel %q version %q: …` | `ReleaseUnavailable` | The release selected from channel `{channel}` can't be used right now because of a problem with the channel or the release. Choose another channel or version, or contact your operator to fix it. |
| Channel lists a release that doesn't exist | `get ClusterRelease %q from channel %q: … not found` | `ReleaseUnavailable` | The release selected from channel `{channel}` can't be used right now because of a problem with the channel or the release. Choose another channel or version, or contact your operator to fix it. |
| Release without an exact Kubernetes version | `ClusterRelease %q must declare an exact Kubernetes version …` | `ReleaseUnavailable` | The release selected from channel `{channel}` can't be used right now because of a problem with the channel or the release. Choose another channel or version, or contact your operator to fix it. |
| Release's machine image not found | `get MachineImage %q for ClusterRelease %q: … not found` | `ReleaseUnavailable` | The release selected from channel `{channel}` can't be used right now because of a problem with the channel or the release. Choose another channel or version, or contact your operator to fix it. |
| Release's node setup can't be rendered | `marshal release bootstrap files: …`, or the same for pre-bootstrap commands or the image iPXE script | `ReleaseUnavailable` | The release selected from channel `{channel}` can't be used right now because of a problem with the channel or the release. Choose another channel or version, or contact your operator to fix it. |
| Control-plane class not found | `resolve control-plane update: get ControlPlaneClass %q: … not found` | `ControlPlaneClassNotFound` | Control-plane class `{controlPlaneClass}` does not exist. Choose a class from `/v1/control-plane-classes`. |
| Control-plane class without replicas | `resolve control-plane update: ControlPlaneClass %q must specify at least one replica` | `ControlPlaneClassMisconfigured` | Control-plane class `{controlPlaneClass}` can't be used right now: it is misconfigured. Choose another class, or contact your operator to fix it. |
| Custom authentication requested | `… validate cluster spec: Custom authentication is not supported` | `AuthenticationNotSupported` | Custom authentication is not supported; remove `authentication`. |
| Network ranges other than one IPv4 pod and one IPv4 service range | `Exactly one IPv4 pod range and one IPv4 service range are required` | `InvalidClusterNetworkRanges` | Cluster network: exactly one IPv4 `{pod or service}` CIDR is required. |
| Network range not a valid IPv4 CIDR | `Pod and service ranges must be valid IPv4 CIDRs` | `InvalidClusterNetworkCIDR` | Cluster network: the `{pod or service}` range must be a valid IPv4 CIDR. |
| Pod range too small for the control-plane class | The reconciler's new check | `PodRangeTooSmall` | Cluster network: the pod range is too small for the control-plane class and node pools. Choose a larger pod range, or fewer replicas. |
| Backend cluster deleting while the cluster isn't | `NVKE controller cluster %q is deleting` | `InfrastructureRemoved` | The cluster's infrastructure is being removed by the service. Contact your operator for support. |
| A required backend name or ID missing, or a UID not persisted | `A persisted cluster UID is required before provisioning`, `NVKE controller cluster … name … required`, `… ID must be a nonzero UUID` | `InternalServiceError` | An internal service error occurred. Contact your operator for support. |
| Catalog object read failure other than not found; NVKE controller 5xx, timeout, cancellation, unreadable response or 404 | `get <object> %q: …` other than not found; `NVKE controller request returned HTTP 5xx`, `… timed out …`, `… failed before a response was received`, `NVKE controller cluster not found`, `… returned an invalid cluster response` | `TemporaryError` | A temporary internal server error occurred. It is retried automatically. If it doesn't resolve, contact your operator for support. |
| NVKE controller 4xx | `update nvke controller cluster %q: NVKE controller request returned HTTP 4xx: …`, or the same for create | None: matched by HTTP status and message | See [NVKE controller 4xx errors](#nvke-controller-4xx-errors) |

An NVKE controller 404 reaches a condition only when an object disappears between the reconciler's lookup and its next call. The next reconcile looks it up again, so it is treated as temporary. A cluster whose backend was deleted outside the cluster service is recreated by the next reconcile; clusters are deleted through the cluster service only.

### Node-pool errors

Each mapped error starts with "Node pool `{nodePool}`:". The not-yet-reported message is not associated with a particular pool and has no prefix.

| Error | Message today, after `reconcile node pool %q:` | Public message after the prefix |
|---|---|---|
| Not reported yet | `Condition not yet reported` | Node pool configuration has not been processed yet (no prefix) |
| Node profile not found | `no NodeProfile publishes node profile %q` | node profile `{nodeProfile}` does not exist. Choose a profile from `/v1/node-profiles`. |
| Node profile deprecated | `NodeProfile %q for node profile %q is deprecated` | node profile `{nodeProfile}` is deprecated and can't be selected. Choose another profile. |
| Node profile published by more than one NodeProfile | `node profile %q is published by more than one NodeProfile` | node profile `{nodeProfile}` can't be used right now: it is misconfigured. Choose another profile, or contact your operator to fix it. |
| Node profile's machine image not found | `get MachineImage %q for NodeProfile %q: … not found` | node profile `{nodeProfile}` can't be used right now: its machine image isn't available. Choose another profile, or contact your operator to fix it. |
| Pod range too small for the pool's replicas | The reconciler's new check | the cluster's pod range is too small for this node pool's replicas. Choose fewer replicas, or a larger pod range. |
| Node-pool template missing or invalid | `parse nodepoolTmpl: …` (or interpolate, decode), `… must contain a machineTemplate manifest` | it can't be configured because of a service configuration problem. It is retried automatically. If it doesn't resolve, contact your operator for support. |
| Pool belongs to another backend cluster, cluster ID missing, or the pool summary can't be computed | `node pool %q does not belong to cluster %q`, `resolve node pool %q request: A resolved cluster ID is required before creating node pools`, `summarize node pool Ready condition: …` | an internal service error occurred. Contact your operator for support. |
| Node profile read failure; NVKE controller 5xx, timeout or unreadable response on find, create, update or delete | `get pinned NodeProfile %q: …`, `find nvke controller node pool %q: …` (or create, update, delete) with a 5xx, timeout or unreadable response | a temporary internal server error occurred. It is retried automatically. If it doesn't resolve, contact your operator for support. |
| NVKE controller 4xx on create or update | `create nvke controller node pool %q: NVKE controller request returned HTTP 4xx: …`, or the same for update and `update infra of nvke controller node pool %q for release %q` | See [NVKE controller 4xx errors](#nvke-controller-4xx-errors) |

Unchanged messages, after the prefix:

- "Node pool replicas must be a nonnegative count"
- "Node pool rollout requires RollingUpdate …" and the rollout budget sentences

### NVKE controller progress on node pools

| Message today | Public message |
|---|---|
| `NotYetReported` | Node pool status is not available yet |
| `Reported` with an empty message | By condition: "Node pool is provisioning", "Node pool is not yet provisioned" or "Node pool is being deleted" |
| `Waiting for cluster provisioning -- last error: <text>` | Waiting for the cluster to finish provisioning. It is taking longer than expected. It is retried automatically. If it doesn't resolve, contact your operator for support. |
| `<step> (…) -- retrying` or `-- last error: <text>` | As for the cluster, with "Node pool" in place of "Cluster" |
| `Canceling provision workflow` | Stopping in-progress provisioning |
| `Workflow failed: <text>` | Node pool provisioning failed. Contact your operator for support. (Deletion: "Node pool deletion failed. …") |

Unchanged messages:

- "Not yet provisioned"
- "Starting provisioning"
- "Waiting for cluster provisioning", with or without "-- retrying"
- "Node pool deletion in progress"
- "Triggering teardown of nodes"
- "Waiting for nodes to be deleted"
- "Node pool removal is in progress"

## Compatibility and testing

The reconciler's specific reasons replace `ReconcileFailed` in stored cluster errors. Automation that checks that reason must handle the new values. Node-pool error formatting also changes to identify the pool on each line. While the NVKE controller reports an operator operation in progress, the reconciler waits instead of sending a change that would be rejected with a 409. Rendering the public view does not modify the stored resource.

Four kinds of tests are added:

- **Unit tests** in the tenant API, table-driven like the existing projection tests, for the catalog, the response rendering, `ControlPlaneUpdating` and the flag.
- **Reconciler tests** with envtest, next to the existing `NVKECluster` reconciler tests, for the reconciler changes.
- **A chart test** for the Helm argument.
- **One envtest integration test** of the tenant API: a cluster with errors, read with the flag unset and with each value.

The tests cover:

- **Catalog matching:** each entry against the real source text it matches, taken from source constants or format strings where possible, including the unchanged phrases and the retry suffixes.
- **Reconciler changes:** the new reasons on `ClusterReconciled`, a pool name on every node-pool error line, the reconciler check for a pod range too small for the control-plane class or a node pool's replicas, and the wait while an operator operation is in progress.
- **Configuration:** the default and both public views, rejection of unknown flag values, and the Helm argument.
- **Response rendering:** allowed conditions, preserved fields, several problems in one summary, identical lines written once, unchanged reasons, field naming, and both unmatched-message settings.
- **Message values:** pool names, node-profile names and label or taint keys shown only when they match the tenant's spec, and no internal names in rendered messages.
- **Control-plane updates:** either source True, both False or absent, the three fixed reasons, upgrade and replacement wording, and no effect on `Ready` or `Available`.

## Open questions

- Should messages name the tenant catalog endpoints, such as `/v1/cluster-release-channels`, or describe them in words?
- Should this work add CRD rules that copy the NVKE controller's limits, such as network range sizes, reserved label and taint domains, and name lengths? A tenant would then be refused when submitting the spec, instead of seeing a masked error later. The copied limits would need a test against the NVKE controller's values to catch drift.
