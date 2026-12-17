# Public view of tenant conditions: design

> **Status:** proposal. The decision this design rests on is recorded in [cluster-service/docs/adrs/20261215-tenant-condition-public-view.md](../../cluster-service/docs/adrs/20261215-tenant-condition-public-view.md), also `proposed`.

## Summary

A tenant API deployment can turn on a public view of `NVKECluster` conditions with `--public-conditions`. The public view is a step applied to the response after the stored resource is projected. It keeps a short list of conditions, replaces their messages with wording from a built-in message catalogue, and adds `ControlPlaneUpdating`. The stored conditions, the `NVKECluster` reconciler's behaviour and the view operators see are unchanged, apart from two reconciler changes that make messages easier to match: specific reasons for cluster errors, and the node pool named on every line of a node-pool error.

## Background

### The conditions today

The cluster's `Ready` summarises `Available` and `Synced`. `Available` summarises `ControlPlaneReady`, which summarises the `NVKEController*` conditions copied from the NVKE controller. `Synced` summarises `ClusterReconciled` and `NodePoolsReconciled`, which the reconciler writes. Each node pool's `Ready` summarises that pool's `NVKEControllerProvisioned`, `NVKEControllerProvisioning` and `NVKEControllerDeleting`. `Deleting` and `ReleaseSupported` stand alone.

A summary's message lists each problem under the names of the conditions it came from:

```
* Synced:
  * ClusterReconciled: get MachineImage "missing-image" for ClusterRelease "test-release": MachineImage.service.nvke.nvidia.com "missing-image" not found
```

### What a tenant sees

The tenant API returns all of these conditions. Their messages come from three places:

- **The NVKE controller's progress text**, copied into the `NVKEController*` conditions: workflow step names, retry counts, elapsed times and the last error.
- **The reconciler's own errors**, in `ClusterReconciled` and `NodePoolsReconciled`. All of them use the reason `ReconcileFailed`, and errors for every node pool are joined into one `NodePoolsReconciled` message.
- **NVKE controller error responses**, which the reconciler wraps, for example `update nvke controller cluster "<name>-<hash8>": NVKE controller request returned HTTP 400: <NVKE controller text>`. The wrapping names the backend cluster, and the NVKE controller's text uses its own field names.

Operators need all of this. External tenants should see neither the internal names nor the internal mechanism, and often can't act on what the messages say.

## Selecting the view

One flag on the tenant API selects the view for the whole deployment:

| Flag | View | Message with no catalogue entry |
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

Deployments for external tenants use `hide-unmatched`. Deployments for internal teams use `expose-unmatched` or leave the flag unset. Leaving it unset keeps today's behaviour, so existing deployments need no change. The Helm installation guide documents the flag next to field naming.

Only the tenant API takes the flag. The operator API serves catalogue resources only, not `NVKECluster`.

The OpenAPI document does not change. Conditions keep their shape (`type`, `status`, `reason`, `message`, `lastTransitionTime`, `observedGeneration`); only which conditions appear and their reasons and messages differ.

## What the public view shows

```
stored NVKECluster ──project──► response                          (flag not set)
                       │
                       └──► public view ──► response              (flag set)
                              1. keep the allowed conditions
                              2. replace their messages from the catalogue
                              3. add ControlPlaneUpdating
```

**Allowed conditions.** The cluster's `Ready`, `Available`, `Synced`, `Deleting` and `ReleaseSupported`, each node pool's `Ready`, and `ControlPlaneUpdating`. Every other condition is hidden, including one added later.

**Status and timestamps** are the stored ones. Condition types are unchanged, so `kubectl wait --for=condition=Ready` and existing clients behave the same in both views.

**Messages.** `Ready`, `Available` and `Synced` on the cluster and `Ready` on node pools get catalogue messages. `Deleting` and `ReleaseSupported` messages are already in tenant terms and are kept. For a summary condition, the public view splits the stored message into one line per problem, maps each line through the catalogue, and joins the mapped lines again, without condition names. No problem is dropped. Only lines that are exactly the same are written once: for example, three conditions not yet reported become one "Cluster status is not available yet". Node-pool lines never collapse, because each starts with its pool name. A cause stays visible: a spec error from `ClusterReconciled` appears in `Ready` next to "Cluster status is not available yet".

**Reasons.** A summary condition with one problem takes that entry's public reason. One with several problems keeps its own summary reason, such as `NotReady` or `NotSynced`, which is already in tenant terms; each line's message carries what its own reason would have said:

```yaml
- type: Ready
  status: "False"
  reason: NotReady
  message: |-
    Release channel stable does not exist. Choose a channel from /v1/cluster-release-channels.
    Node pool workers: node profile gpu-large does not exist. Choose a profile from /v1/node-profiles.
```

## Matching messages

How a message is matched depends on where it comes from.

| Source | Matched by | Needs |
|---|---|---|
| Reconciler errors on `ClusterReconciled` | Reason | Reconciler sets a specific reason |
| Reconciler errors on `NodePoolsReconciled` | Text, one line at a time | Reconciler names the pool on every line |
| NVKE controller progress text | Exact phrase, plus one pattern for the retry suffixes | Nothing |
| NVKE controller 4xx error responses | HTTP status and message pattern | Nothing; see [NVKE controller 4xx errors](#nvke-controller-4xx-errors) |

### Cluster errors: by reason

Where the reconciler records an error on `ClusterReconciled`, it classifies the error and sets a specific reason in place of `ReconcileFailed`, for example `ReleaseChannelNotFound`, `ServiceConfigurationError` or `TemporaryError`. The error type is known at that point: the reconciler's own sentinel errors, `nvkecontroller.HTTPError` with its status, not-found errors from the Kubernetes API, and terminal errors. The message keeps the full internal text, so operators lose nothing. The public view looks up the reason; it never matches the reconciler's text.

Operators see the new reasons too. Automation that tests for `reason == ReconcileFailed` must accept them.

### Node-pool errors: by text, one line at a time

`NodePoolsReconciled` holds every pool's errors in one message, one line per error, under one reason, so one reason can't describe each pool. The public view splits the message into lines, matches each line, prefixes the result with "Node pool `{nodePool}`:" and joins the lines.

Today a pool's update error and node-profile error are joined first and wrapped with `reconcile node pool %q:` after, so only the first line names the pool. The reconciler will wrap each error with the pool name before joining. Operators reading `NodePoolsReconciled` then see each line's pool too.

The pool and node-profile names are taken from the line and used only if they match a pool or node profile in the tenant's spec. Otherwise the line gets the generic message.

Recording each pool's error on the pool itself would allow matching by reason. That needs a per-pool status field and a larger reconciler change, and is not part of this design.

### NVKE controller progress text: by phrase

The NVKE controller sends text only, so the catalogue matches its fixed phrases. One pattern covers the retry suffixes: `(<N> attempts have failed so far, <elapsed> elapsed) -- retrying` and `… -- last error: <text>`.

## Catalogue entries

Each entry holds:

- the source condition and the match key: a reason, a phrase or a pattern;
- the public reason;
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

**Placeholders** take values only from the tenant's resource: `metadata.name` and spec values such as a node-pool name, channel, version or control-plane class. They never take values from the matched text, except the node-pool and node-profile names checked against the spec as described above. A rendered message never contains a backend cluster name. The tenant's own `{version}` is echoed back as they wrote it: admission checks only its length.

**Field names** in messages use the deployment's `--field-naming`, so a message says `release.channel.version` or the camelCase form to match the API the tenant calls.

**Release names are never shown.** The tenant channel endpoint lists versions, not ClusterRelease names, so a message about a broken release names the channel and version instead.

**Catalogue endpoints.** A message about a name that doesn't exist points the tenant to the endpoint that lists valid names: `/v1/cluster-release-channels`, `/v1/control-plane-classes` or `/v1/node-profiles`.

## Unmatched messages

A message that no entry matches depends on the flag:

- **`hide-unmatched`:** a generic message for the operation, such as "The cluster could not be updated. Contact your operator for support." It never shows internal wording, but hides the cause until an entry is added.
- **`expose-unmatched`:** the message as it is, without the internal layers in front of it:
  - the condition names a summary adds, such as `* Synced:` and `* ClusterReconciled:`;
  - for an NVKE controller error, the reconciler's wrapping, such as `update nvke controller cluster "<name>":`, which names the backend cluster;
  - the `NVKE controller request returned HTTP <code>:` prefix.

  The NVKE controller's own text is unchanged and may still contain internal details.

NVKE controller 4xx errors don't reach this fallback: each has its own handling.

## ControlPlaneUpdating

The public view hides `NVKEControllerControlPlaneUpgrading` and `NVKEControllerCPNodesRecycling`, and neither is an input to `Ready` or `Available`. Without a replacement, a tenant can't see that a control-plane update is running or that it finished.

| | |
|---|---|
| Where | The cluster |
| True when | Either source condition is True |
| False when | Both are False or absent |
| Message when True | "Upgrading the control plane to Kubernetes `{version}`." while the Kubernetes version changes, with `{version}` from the cluster's resolved release; otherwise "Replacing the control-plane nodes." |
| Effect on `Ready` and `Available` | None |

It reports every control-plane update, whoever caused it: a tenant's change, a newer release the operator published to the tenant's channel, or an operator's node-image change. The NVKE controller doesn't record the cause, and an operator-caused upgrade is already visible to the tenant through `current_release`. Messages don't mention a cause.

It shows progress, not failure. The NVKE controller retries a failed control-plane update without limit and never records a failure, so a stuck update looks like one still running. On a single-node control plane a node replacement can't complete, because the etcd quorum check blocks it, so the condition stays True.

## NVKE controller 4xx errors

An NVKE controller 4xx error a tenant can cause is handled one by one:

1. **Confirm it can be reached** through the tenant API.
2. **Fail fast in the cluster service where it can check the input.** The tenant gets an error at once, in their own field names, instead of a condition later. Checks are CRD validation rules on the spec, or reconciler checks that return a terminal invalid-spec error so the reconciler stops retrying.
3. **Otherwise mask the message.** The catalogue entry replaces the NVKE controller's text with tenant wording. The reconciler's wrapping and the HTTP prefix are always dropped.

| Error | Handling |
|---|---|
| Pod or service range size, private ranges, overlap | CRD rules |
| Pod range too small for the control-plane class or a node pool's replicas, including a class change | Reconciler check before calling the NVKE controller |
| Kubernetes downgrade, or skipping a minor version | Release resolution skips versions below the current one and more than one minor above it |
| Cluster plus node-pool name too long | CRD rule using `metadata.name` |
| Reserved label or taint domains | CRD rules |
| ClusterRelease Kubernetes version with a suffix | CRD rule on the ClusterRelease (operator side) |
| A change while an operator operation holds the cluster (409) | Masked: "The change can't be applied yet because maintenance is in progress on this cluster. It is retried automatically. If it doesn't resolve, contact your operator for support." The reconciler waits instead of calling while the NVKE controller reports an update in progress |
| Upgrade blocked by node pools on an older version | Masked: "The upgrade can't be applied because some node pools run a Kubernetes version that is too old. Contact your operator for support." |
| An upgrade already in progress | Masked: "An upgrade is already in progress. The new version is applied after it finishes. It is retried automatically. If it doesn't resolve, contact your operator for support." |
| Errors that need a control-plane VIP: more than one control-plane replica, a Kubernetes upgrade, or replacing control-plane nodes | The NVKE controller's text as it is, without the reconciler's wrapping and the HTTP prefix, until the infrastructure no longer needs a VIP. These entries are removed then |

CRD rules copy limits the NVKE controller enforces: range sizes, reserved domains and name lengths. A unit test that compares them with the NVKE controller's values catches drift, once those values are exported.

Other 4xx errors can't be reached through the cluster service: it never sends the fields involved, or it checks first. Any that do arrive, and any 5xx, timeout or unreadable response, get the temporary-error message.

## Message catalogue

Messages not listed are shown as they are: they describe the cluster in Kubernetes terms and name nothing internal. Healthy conditions have no message.

### NVKE controller progress on the cluster

| Message today | Public reason | Public message |
|---|---|---|
| `Condition not yet reported`, or `NotYetReported` | `StatusPending` | Cluster status is not available yet |
| `Reported` with an empty message | `Provisioning`, `NotProvisioned` or `Deleting` | By condition: "Cluster is provisioning", "Cluster is not yet provisioned" or "Cluster is being deleted" |
| `Configuring kube-vip on initial node` | `Provisioning` | Configuring the control-plane endpoint on the first control-plane node |
| `Installing kube-local DNS` | `Provisioning` | Installing cluster DNS |
| `Canceling provision workflow` | `Deleting` | Stopping in-progress provisioning |
| `Deleting etcd encryption key secret` | `Deleting` | Cleaning up cluster resources |
| `<step> (… attempts have failed so far, … elapsed) -- retrying` | `ProvisioningRetrying` or `DeletingRetrying` | Cluster provisioning is in progress. A step failed and is being retried. (Deletion: "Cluster deletion is in progress. …") |
| `<step> (…) -- last error: <text>` | `ProvisioningDelayed` or `DeletingDelayed` | Cluster provisioning is taking longer than expected. It is retried automatically. If it doesn't resolve, contact your operator for support. (Deletion likewise) |
| `Workflow failed: <text>` on deletion | `DeletionFailed` | Cluster deletion failed. Contact your operator for support. |

Shown as they are: "Not yet provisioned", "Starting provisioning", "Waiting for a control plane node to be ready to join", "Labeling system namespaces for Pod Security Admission", "Initializing Kubernetes control plane", "Installing cluster networking", "Cluster deletion is pending", "Tearing down node pools", "Waiting for node pools to be deleted", "Tearing down control-plane nodes", "Waiting for control-plane nodes to be deleted".

### Cluster errors

| Error | Public reason | Public message |
|---|---|---|
| Not reported yet | `ConfigurationPending` | Cluster configuration has not been processed yet |
| Infrastructure template missing, empty or invalid | `ServiceConfigurationError` | The cluster can't be configured because of a service configuration problem. It is retried automatically. If it doesn't resolve, contact your operator for support. |
| Requested channel version doesn't parse | `InvalidReleaseVersion` | Release version `{version}` is not a valid version. Set `release.channel.version` to a version such as 1.36, or leave it empty to follow the channel. |
| Release channel not found | `ReleaseChannelNotFound` | Release channel `{channel}` does not exist. Choose a channel from `/v1/cluster-release-channels`. |
| No release in the channel qualifies for the version | `ReleaseNotAvailable` | Release channel `{channel}` has no available release for version `{version}`. Choose another version or channel, or contact your operator. |
| Channel's version list misconfigured | `ReleaseUnavailable` | Channel `{channel}` can't be used right now: its list of versions is misconfigured. Choose another channel or version, or contact your operator to fix the channel. |
| Channel lists a release that doesn't exist | `ReleaseUnavailable` | The release selected from channel `{channel}` can't be used right now: the channel lists a release that doesn't exist. Choose another channel or version, or contact your operator to fix the channel. |
| Release without an exact Kubernetes version | `ReleaseUnavailable` | The release selected from channel `{channel}` can't be used right now: it doesn't specify an exact Kubernetes version. Choose another channel or version, or contact your operator to fix this release. |
| Release's machine image not found | `ReleaseUnavailable` | The release selected from channel `{channel}` can't be used right now: its machine image isn't available. Choose another channel or version, or contact your operator to fix this release. |
| Release's node setup can't be rendered | `ReleaseUnavailable` | The release selected from channel `{channel}` can't be used right now: its node setup configuration is invalid. Choose another channel or version, or contact your operator to fix this release. |
| Control-plane class not found | `ControlPlaneClassNotFound` | Control-plane class `{controlPlaneClass}` does not exist. Choose a class from `/v1/control-plane-classes`. |
| Control-plane class without replicas | `ControlPlaneClassMisconfigured` | Control-plane class `{controlPlaneClass}` can't be used right now: it is misconfigured. Choose another class, or contact your operator to fix it. |
| Custom authentication requested | `InvalidSpec` | Custom authentication is not supported; remove `authentication`. |
| Network ranges other than one IPv4 pod and one IPv4 service range | `InvalidClusterNetwork` | Cluster network: exactly one IPv4 `{pod or service}` CIDR is required. |
| Network range not a valid IPv4 CIDR | `InvalidClusterNetwork` | Cluster network: the `{pod or service}` range must be a valid IPv4 CIDR. |
| Backend cluster deleting while the cluster isn't | `InfrastructureRemoved` | The cluster's infrastructure is being removed by the service. Contact your operator for support. |
| A required backend name or ID missing, or a UID not persisted | `InternalServiceError` | An internal service error occurred. Contact your operator for support. |
| Catalogue object read failure other than not found; NVKE controller 5xx, timeout, cancellation, unreadable response or 404 | `TemporaryError` | A temporary internal server error occurred. It is retried automatically. If it doesn't resolve, contact your operator for support. |
| NVKE controller 4xx | Per error | See [NVKE controller 4xx errors](#nvke-controller-4xx-errors) |

An NVKE controller 404 reaches a condition only when an object disappears between the reconciler's lookup and its next call. The next reconcile looks it up again, so it is treated as temporary. A cluster whose backend was deleted outside the cluster service is recreated by the next reconcile; clusters are deleted through the cluster service only.

### Node-pool errors

Every line starts with "Node pool `{nodePool}`:".

| Error | Public reason | Public message after the prefix |
|---|---|---|
| Not reported yet | `ConfigurationPending` | Node pool configuration has not been processed yet (no prefix) |
| Node profile not found | `NodeProfileNotFound` | node profile `{nodeProfile}` does not exist. Choose a profile from `/v1/node-profiles`. |
| Node profile deprecated | `NodeProfileDeprecated` | node profile `{nodeProfile}` is deprecated and can't be selected. Choose another profile. |
| Node profile published by more than one NodeProfile | `NodeProfileCatalogError` | node profile `{nodeProfile}` can't be used right now: it is misconfigured. Choose another profile, or contact your operator to fix it. |
| Node profile's machine image not found | `NodeProfileCatalogError` | node profile `{nodeProfile}` can't be used right now: its machine image isn't available. Choose another profile, or contact your operator to fix it. |
| Invalid replicas | `InvalidNodePoolSpec` | replicas must be zero or greater |
| Invalid rollout settings | `InvalidNodePoolSpec` | The reconciler's sentence as it is: it names only spec fields |
| Node-pool template missing or invalid | `ServiceConfigurationError` | it can't be configured because of a service configuration problem. It is retried automatically. If it doesn't resolve, contact your operator for support. |
| Pool belongs to another backend cluster, cluster ID missing, or the pool summary can't be computed | `InternalServiceError` | an internal service error occurred. Contact your operator for support. |
| Node profile read failure; NVKE controller 5xx, timeout or unreadable response on find, create, update or delete | `TemporaryError` | a temporary internal server error occurred. It is retried automatically. If it doesn't resolve, contact your operator for support. |
| NVKE controller 4xx on create or update | Per error | See [NVKE controller 4xx errors](#nvke-controller-4xx-errors) |

### NVKE controller progress on node pools

| Message today | Public reason | Public message |
|---|---|---|
| `NotYetReported` | `StatusPending` | Node pool status is not available yet |
| `Reported` with an empty message | `Provisioning`, `NotProvisioned` or `Deleting` | By condition: "Node pool is provisioning", "Node pool is not yet provisioned" or "Node pool is being deleted" |
| `Waiting for cluster provisioning -- last error: <text>` | `WaitingForCluster` | Waiting for the cluster to finish provisioning. It is taking longer than expected. It is retried automatically. If it doesn't resolve, contact your operator for support. |
| `<step> (…) -- retrying` or `-- last error: <text>` | `ProvisioningRetrying`, `ProvisioningDelayed`, `DeletingRetrying` or `DeletingDelayed` | As for the cluster, with "Node pool" in place of "Cluster" |
| `Canceling provision workflow` | `Deleting` | Stopping in-progress provisioning |
| `Workflow failed: <text>` | `ProvisioningFailed` or `DeletionFailed` | Node pool provisioning failed. Contact your operator for support. (Deletion: "Node pool deletion failed. …") |

Shown as they are: "Not yet provisioned", "Starting provisioning", "Waiting for cluster provisioning" with or without "-- retrying", "Node pool deletion in progress", "Triggering teardown of nodes", "Waiting for nodes to be deleted", "Node pool removal is in progress".

## Testing

- Each catalogue entry has a unit test that feeds it the real source text, taken from the error constants or format strings in code where possible. A reworded source message then fails a test instead of passing internal text through.
- The reconciler's tests cover the new reasons and the per-line node-pool names in the stored conditions.
- Tests for the response step cover the three flag values, the allowed conditions, the summary rendering with several problems, and `ControlPlaneUpdating`.

## Open questions

- Should messages name the tenant catalogue endpoints, such as `/v1/cluster-release-channels`, or describe them in words?
