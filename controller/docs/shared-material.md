# Control-plane shared material

Every control-plane node of a workload cluster holds the same CA and service-account key pairs,
the cluster's **shared material**:

| Files in `/etc/kubernetes/pki` | Key pair |
|---|---|
| `ca.crt`, `ca.key` | Cluster CA |
| `front-proxy-ca.crt`, `front-proxy-ca.key` | Front-proxy CA |
| `etcd/ca.crt`, `etcd/ca.key` | etcd CA |
| `sa.key`, `sa.pub` | Service-account signing key |

Each of these private keys gives its holder admin access to the cluster. `kubeadm init` creates
them on the first control-plane node. Every control-plane node that joins later needs a copy before
`kubeadm join` runs. The cluster's `sharedMaterialMode` sets how that copy travels.

## Modes

| `sharedMaterialMode` | How a joining control-plane node gets the shared material | What the NVKE controller handles |
|---|---|---|
| `sealed` | The controller relays a copy that a joined control-plane node encrypted to a one-time key the joining node made | Ciphertext only |
| `legacy` | `kubeadm init --upload-certs` uploads the keys to the `kubeadm-certs` Secret in `kube-system`, encrypted under a certificate key. Each join downloads them with that key | The certificate key, in memory |

`sealed` is the **relay** mode. In it:

- The controller stores no certificate or key. The `DeliverSharedMaterial` activity takes a node
  ID and returns nothing, so no key or sealed copy enters Temporal history.
- The cluster's Kubernetes API holds no copy: `kube-system` has no `kubeadm-certs` Secret.
- Each hop is the controller's connection to a node agent: mTLS for a node created while the site
  set `spiffe.enabled` or `nodeAgent.externalMTLS.enabled`, plaintext gRPC otherwise. On plaintext,
  anyone who can reach the agent's port controls the node, and sealing doesn't protect the
  material ([plaintext gRPC](../../agent/docs/SECURITY.md#2-plaintext-grpc-enabled-outside-development)).

`sealed` uses HPKE (RFC 9180) with MLKEM1024-P384, the ML-KEM-1024 and P-384 hybrid KEM,
HKDF-SHA384 and AES-256-GCM. The HPKE info carries the cluster ID. The joining node records the
cluster ID at `BeginSharedMaterialReceive` and opens a copy only if it was sealed for that cluster.

In every mode, each control-plane node keeps the shared material on its disk, and root on that node
can read it.

## Choose a mode

Set `sharedMaterialMode` in the create request, `POST /api/clusters`, or in the spec file you pass
to `nvkectl create cluster -f`:

```yaml
sharedMaterialMode: sealed
```

- With no `sharedMaterialMode`, the cluster gets the site default
  ([Site default](#site-default)), `sealed` unless the operator set `legacy`.
- A create request that names `sealed` gets `sealed` whatever the site default.
- A create request with `legacy` fails with `400`.
- The mode is fixed at create. An update request that names `sharedMaterialMode` fails with `400`.

`legacy` keeps existing clusters working; it isn't a mode to choose for a new one. Nobody creating a
cluster can ask for it. A new cluster gets `legacy` only from the site default, which an operator
sets while the site's node images still carry a node agent without the relay.

Every cluster response reports the mode, `legacy` included:

```bash
curl -s http://<MANAGEMENT_ADDRESS>:30080/api/clusters/<CLUSTER_ID> | jq -r .sharedMaterialMode
```

If API authentication is on, add `-H "Authorization: Bearer <TOKEN>"`, as described in
[Secure the NVKE API](../../docs/operate/api-authentication.md).

The database migration that adds the `shared_material_mode` column sets every existing cluster to
`legacy`. An adopted cluster is also `legacy`. A `legacy` cluster keeps working as before: it keeps
`--upload-certs` for its whole life. Moving it to `sealed` isn't built.

### Site default

The controller setting `sharedMaterial.defaultMode` is the mode a create request with no
`sharedMaterialMode` gets: `sealed` or `legacy`. The chart sets it from the value of the same name,
which defaults to `sealed`. The chart refuses any other value at render, and the controller at
startup.

A site whose node images carry a node agent without the relay sets `legacy`. There, a create with
no `sharedMaterialMode` makes a `legacy` cluster, whose init doesn't check the agent for the relay.
To move the site to `sealed`:

1. Roll out node images whose node agent has the relay.
2. Create a canary cluster with `sharedMaterialMode: sealed`. It is `sealed` on a `legacy` site.
3. On the canary, add or replace a control-plane node, and check that it joins and that
   `kubeadm-certs` is absent ([What you see](#what-you-see)).
4. Set `sharedMaterial.defaultMode` to `sealed` and upgrade the chart. The controller reads the
   setting at startup, and the chart restarts its pods when the setting changes.

Clusters created as `legacy` stay `legacy`.

## How a control-plane node gets the shared material

1. **Init.** The `KubeadmInit` activity first checks that the init node's agent has the relay: it
   sends `BeginSharedMaterialReceive` with an empty request, which such an agent refuses with
   `InvalidArgument` and nothing else. It then sends `ExecuteKubeadmInit` with `relay_shared_material` set and `cluster_id` set to the
   cluster's UUID. The node agent claims the PKI directory for the
   cluster ([Cluster marker](#cluster-marker)) and runs `kubeadm init` without `--upload-certs`.
2. **Relay.** For each later control-plane node, the `DeliverSharedMaterial` activity runs after
   the pre-join cleanup and before `KubeadmJoin`:
   1. `BeginSharedMaterialReceive` on the joining node makes a one-time key and returns its public
      half.
   2. `ExportSharedMaterial` on a source node checks its marker, reads the shared material, checks
      each key pair and seals the material to that key. When a source fails, the relay asks the
      next source with the same key ([Source nodes](#source-nodes)).
   3. `InstallSharedMaterial` on the joining node opens the copy, checks that each private key
      matches its certificate or public key, claims the PKI directory for the cluster, and writes
      the files.
3. **Join.** `KubeadmJoin` reuses the cluster's join command if the controller fetched it in the
   last five minutes. Otherwise it calls `GetKubeadmJoinCommand` on a source node, which runs
   `kubeadm token create --print-join-command` and uploads no certificates. The node joins with no
   certificate key.

On a relay cluster, a worker node gets no shared material, and its join also uses
`GetKubeadmJoinCommand`.

### Source nodes

A source node is a control-plane node of the cluster that is joined, has an address, has no delete
requested or in progress, and isn't the joining node. The relay and `GetKubeadmJoinCommand`
try the sources in one order: nodes whose `kubernetesReady` and `nodeAgentReady` conditions are
`True` first, then the oldest, then by node ID.

Each call to a source gets 30 seconds. After any error, `ExportSharedMaterial` and
`GetKubeadmJoinCommand` move to the next source, and the controller logs
`join source failed; trying the next source`. When every source fails, the error lists each
source's error.

A relay cluster can add or replace a control-plane node only while a source node has the cluster's
material and its marker. A `legacy` join is unchanged: it takes its join strings from one joined
control-plane node and tries no other, because each request uploads certificates.

The one-time key lives in the joining node agent's memory. Opening a copy, a later
`BeginSharedMaterialReceive` or an agent restart drops it. After 15 minutes (`PendingKeyTTL`) it no
longer opens a copy. One-time keys held in a TPM aren't built.

## Cluster marker

Each control-plane node of a relay cluster records the cluster that owns its PKI directory in
`/etc/kubernetes/pki/nvke-cluster`. The node agent's `agent/internal/pkidir` writes it, and so does
external-PKI init:

- The first control-plane node claims the directory at init, before `kubeadm init` writes any key.
  Init fails with `Internal` when the agent can't save the marker.
- A joining node claims the directory at `InstallSharedMaterial`, after the copy passes its checks
  and before it writes the material. A failed install claims nothing.
- `kubeadm reset` removes the marker with the rest of `/etc/kubernetes/pki`. Node teardown and the
  cleanup before each control-plane join both run it.

The marker refuses these requests with `FailedPrecondition`:

- `ExportSharedMaterial` on a node with no marker.
- `ExportSharedMaterial` for a cluster ID that differs from the marker.
- `InstallSharedMaterial`, or `ExecuteKubeadmInit` with `relay_shared_material`, on a node marked
  for another cluster.
- `InstallSharedMaterial`, or `ExecuteKubeadmInit` with `relay_shared_material`, on a node with no
  marker that holds a CA or service-account key file ([Init failures](#init-failures)).

`ExecuteKubeadmInit` with `relay_shared_material` and no valid `cluster_id` fails with
`InvalidArgument`.

## What you see

On the workload cluster, `kubeadm-certs` is absent:

```bash
kubectl get secret kubeadm-certs -n kube-system
```

On a relay cluster this returns `NotFound`, unless a controller from before the relay joined a
control-plane node in the last two hours ([Controller rollback](#controller-rollback)). On a
`legacy` cluster, kubeadm deletes the Secret two hours after each upload, so `NotFound` there proves
nothing.

In Temporal, each control-plane node's `JoinNode` workflow, ID `join-node-<NODE_ID>`, runs a
`DeliverSharedMaterial` activity before `KubeadmJoin`. On a `legacy` cluster it returns at once.

On a control-plane node, the agent's audit log `/var/log/nvke-agent-audit.log` has a
`grpc request received` record for each relay request, with its `method` and `error`:

```bash
sudo grep -E 'SharedMaterial|GetKubeadmJoinCommand' /var/log/nvke-agent-audit.log
```

The `method` values are `/proto.NodeAgent/BeginSharedMaterialReceive`,
`/proto.NodeAgent/ExportSharedMaterial`, `/proto.NodeAgent/InstallSharedMaterial` and
`/proto.NodeAgent/GetKubeadmJoinCommand`. No log holds a request or response payload. Errors
name nodes, files and the check that failed, never key contents.

The node's cluster marker:

```bash
sudo cat /etc/kubernetes/pki/nvke-cluster
```

## Failures and retries

`DeliverSharedMaterial` makes up to three attempts of two minutes each. Each attempt starts again
at `BeginSharedMaterialReceive`, which makes a new one-time key.

| Error | Cause |
|---|---|
| `Unavailable`, `DeadlineExceeded`, `Aborted`, `Internal` | The agent is unreachable or timed out, the agent's mTLS check refused the controller's identity, no pending one-time key on the joining node opens the copy, the PKI directory failed, or the agent couldn't save the marker |
| `FailedPrecondition` | The marker refused the request, the cluster ID differs from the one `BeginSharedMaterialReceive` recorded, the material is malformed, a key doesn't match its certificate, the joining node holds different material, or the source node lacks the material |
| `InvalidArgument`, `PermissionDenied` | The cluster ID isn't a UUID, the recipient's public key doesn't parse or carries an attestation, or the agent refused the caller |
| `Unimplemented` | The source or joining node runs an agent without the relay requests. The error says to upgrade the node agent. The relay never falls back to `--upload-certs` |
| `no joined control-plane node to export the shared material from` | No source node |
| `node is not a control-plane node of the cluster` | The joining node isn't one of the cluster's control-plane nodes |

The activity retries every error except a deleted cluster or node. Then it fails at once with
`cluster not found in database` or `node not found in database`, of the non-retryable type
`db.ErrNotFound`.

A failed `DeliverSharedMaterial` fails that `JoinNode` run. The control-plane controller retries
`JoinNode` up to five runs, then starts five more once other ready nodes have had a turn, with no
overall limit. Each run resets the node. When `kubeadm reset` succeeds, that empties
`/etc/kubernetes/pki`, marker included. Then the run starts the relay again. An agent without the
relay, a source without a marker, or no source fails every run the same way, so fix the cause:
upgrade the node agents, mark a source node ([Controller rollback](#controller-rollback)), or bring
back a joined control-plane node to export from. The node's `conditions.provisioning.message`, from
`GET /api/nodes/<NODE_ID>`, carries the error.

### Init failures

| Error | Cause | Fix |
|---|---|---|
| `SharedMaterialRelayUnsupported`: `the node agent on node <NODE> does not support the shared-material relay` | The init node's agent answered the empty `BeginSharedMaterialReceive` with `Unimplemented`. `kubeadm init` didn't run | Upgrade the agent on that node to a version with the relay, then create the cluster again |
| `the PKI directory is not this cluster's: /etc/kubernetes/pki belongs to cluster "<A>", not "<B>"` | The init node left cluster `<A>` without a successful reset | Reset or reimage the host, then delete and create the cluster again, or let the init retry after the reset |
| `the PKI directory is not this cluster's: /etc/kubernetes/pki already holds <FILE>, and no cluster marker` | The init node holds another cluster's keys with no marker, such as a `legacy` cluster's | The same as the row above |

`SharedMaterialRelayUnsupported`, `KubeadmInitFailed` and `CNIInstallFailed` fail the `KubeadmInit`
activity without a retry. The activity retries other init errors, the marker refusal included. The
cluster's `conditions.provisioning.message` carries the error.

## Controller rollback

Once a site has relay clusters, roll the controller forward rather than back.

A controller from before the relay ignores `shared_material_mode` and joins every cluster's
control-plane nodes through the legacy path. On a `sealed` cluster:

- Each control-plane join runs `kubeadm init phase upload-certs` on a source node, so the
  `kubeadm-certs` Secret holds the keys, encrypted under a certificate key, for kubeadm's two
  hours.
- A node joined that way has no marker. After the relay controller returns, that node refuses
  `ExportSharedMaterial` with `FailedPrecondition`, and the relay moves to the next source. When no
  source has a marker, every control-plane join fails.
- A `JoinNode` run that recorded `DeliverSharedMaterial` can't replay on the older controller. It
  waits until the relay controller returns. Let control-plane joins finish, or terminate their
  `JoinNode` workflows, before the rollback.
- A cluster created by the older controller is `legacy`, the column default.

To recover a relay cluster after the relay controller returns:

1. If a control-plane node still has the marker, replace the control-plane nodes that have none.
   Each replacement gets the material and the marker from a marked source.
2. If no control-plane node has the marker, mark one by hand. On a control-plane node that holds the
   cluster's material, write the cluster's ID, in lowercase as the API returns it and with no
   newline. Then do step 1.

   ```bash
   printf '%s' '<CLUSTER_ID>' | sudo tee /etc/kubernetes/pki/nvke-cluster >/dev/null
   sudo chmod 600 /etc/kubernetes/pki/nvke-cluster
   ```

## Limits

- Recovery after a cluster loses every control-plane node isn't built. With no source node, the
  cluster can't add a control-plane node, and NVKE holds no copy to restore from.
- Escrow isn't built. Its intended shape is a sealed copy, made by a joined control-plane node to a
  recovery key held outside NVKE.
- `legacy` clusters stay `legacy`.
- A caller with the controller's node agent identity can read the shared material. The
  [agent security context](../../agent/docs/SECURITY.md) covers that boundary.
