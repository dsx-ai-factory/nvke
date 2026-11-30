# Let an NVKE controller adopt the cluster it runs on

**Status:** proposed
**Date:** 2026-11-23

## Context

The NVIDIA Kubernetes Engine (NVKE) controller only manages clusters it created
through its own REST API. It can also run on a cluster it did not create, but it
has no record of that cluster. Without a record, the controller cannot manage
anything on the cluster it runs on, not even a worker node pool.

The NVKE controller provisions control-plane machines
through an infrastructure provider and runs `kubeadm init`. It changes a control
plane by replacing nodes, for upgrades, rollouts, rebalancing and remediation.
When the cluster also hosts NVIDIA Infra Controller (NICo), a
replacement control-plane node would come from the NICo running on that same
cluster, so the control plane would depend on a service it hosts. NICo machines
cannot yet boot without the NICo DHCP and API services
([dsx-ai-factory/infra-controller#7568](https://github.com/dsx-ai-factory/infra-controller/issues/7568)).

## Decision

We will add `POST /clusters/self-adopt` to the NVKE controller behind the
`clusterSelfAdoptionEnabled` feature flag, which is off by default.
It records the cluster the controller runs on as an NVKE cluster, without running
`kubeadm`. It only supports adopting itself: the controller reads it with its
own service account and RBAC permissions, and adopts at most one cluster.
The goal is to let NVKE manage worker node pools on that cluster. Its control
plane stays with its operator.

The request carries what NVKE can not read from the cluster:

```json
{
  "name": "mgmt",
  "nico": {"siteID": "<site ID>", "vpcID": "<VPC ID>", "orgID": "<org ID>"},
  "cniPlugin": "ovn-kubernetes",
  "etcdEncrypted": true
}
```

| Field | Meaning |
| --- | --- |
| `name` | Required. The cluster's name in NVKE. |
| `nico.siteID`, `nico.vpcID` | Required. The NICo site and VPC that NVKE creates worker machines in. Workers in that VPC must reach the cluster's API server. |
| `nico.orgID` | Optional. NVKE records it, returns it in the cluster and labels the cluster's metrics with it. |
| `cniPlugin`, `cniVersion` | Optional. Default `ovn-kubernetes` and its default version. They must match the CNI the cluster runs: each worker installs that CNI's packages, and on OVN-Kubernetes NVKE configures Open vSwitch and the OVN zone label on it. |
| `etcdEncrypted` | Required. Whether the cluster encrypts Secrets in etcd. |

The controller reads everything else from the cluster during the request:

- the control-plane nodes, which are the Nodes with the control-plane role
  label. The control plane `desiredSize` is deduced from this as well.
- from `kube-system/kubeadm-config`, the Kubernetes version and the pod and
  service CIDRs.

The request doesn't contain control-plane machine settings because NVKE
doesn't build control-plane machines for an adopted cluster. The adopt request
only reads the cluster. For that, the chart grants the controller's service
account `list` on Nodes and `get` on the `kube-system/kubeadm-config` ConfigMap.
The response is the `Cluster`, with status 201 on success.

The endpoint returns a 400 error when:

- the cluster has no control-plane node, or a control-plane node has no
  InternalIP
- `kubeadm-config` has no pod CIDR
- a cluster is already adopted
- a Cluster API `Cluster` of the same name exists
- `clusterSelfAdoptionEnabled` is false. The message says that self-adoption
  is not enabled on this controller.

The controller records the cluster and its control-plane nodes atomically.
The provisioning workflow then creates only the cluster's Cluster API
`Cluster` and infrastructure cluster. Adopted control-plane nodes don't get a
CAPI `Machine`. On an adopted cluster, the workflow skips `kubeadm init`,
node-local DNS and the Pod Security Admission namespace labels.

The operator keeps the adopted control plane. NVKE will not upgrade, scale,
replace, roll out, remediate or delete adopted control-plane nodes, or change
them in place. NVKE enforces this in three ways:

- **At the API.** `PATCH` refuses control-plane changes, `DELETE` on an adopted
  node is refused, and `DELETE` on the cluster leaves its control plane running
  (see [Deleting an adopted cluster](#deleting-an-adopted-cluster)).
- **With existing settings.** Adopt turns off control-plane recycling, automatic
  scale-down and node rebalancing (`enableCPNodeRecycling`,
  `autoScaleDownDisabled` and `nodeRebalanceDisabled`), and the API refuses to
  turn them back on.
- **At the source of remediation.** NVKE does not copy a recycling request from
  an adopted node's Kubernetes Node
  ([nodestatus/conditions.go](https://github.com/dsx-ai-factory/nvke/blob/22574416f4a3c3aaaf4cb6c877fd142d869e4f4e/controller/internal/controllers/tenant/nodestatus/conditions.go#L19-L22)),
  so it never marks an adopted node for recycling.

NVKE still reaches adopted nodes through their agents:

- to read the cluster's kubeconfig, which it publishes and uses as its own
  client for the cluster
- to mint join tokens, which also re-uploads the control-plane certificates for
  kubeadm
- to upgrade nvke-agent.

Once a cluster is adopted, NVKE can create and manage worker node pools on it as on any other cluster.

### Deleting an adopted cluster

`DELETE /clusters/{clusterID}` on an adopted cluster removes NVKE's records of
the cluster and leaves the cluster running. The operator uses it to undo an
adoption, for example to adopt again with a corrected NICo site or VPC, which no
cluster can change.

The request returns 409 while the cluster has node pools. The operator deletes
those first with `DELETE /nodePools/{nodePoolID}`, which drains each worker,
removes it from the cluster and releases its NICo machine, as on any cluster.
Deleting a regular cluster resets its workers without draining them, which is
fine for a cluster that goes away but not for one that keeps running.

Once the cluster has no node pools, the request marks it deleting and NVKE:

1. deletes the cluster's Cluster API `Cluster` and `NicoCluster`. The
   `NicoCluster` holds no NICo resources, and deleting the `Cluster` never
   touches the cluster's Nodes. The kubeconfig Secrets NVKE published for the
   cluster are owned by the `Cluster` and go with it.
2. deletes the adopted control-plane node records and then the cluster record.

NVKE never drains, resets or removes an adopted control-plane node, and never
changes its etcd membership. It leaves the operator's SPIRE entries in place.
`DELETE /nodes/{nodeID}` still refuses an adopted node. After the delete, the
operator can adopt the cluster again.

## Consequences

The cluster the controller runs on gets an NVKE record without being rebuilt,
and NVKE can manage worker node pools on it. Worker capacity comes from NICo node
pools, so a NICo outage stalls worker provisioning but not the control plane.

An adopted cluster is a partial NVKE cluster:

- Control-plane upgrades and maintenance stay with the operator's own tooling.
- Deleting the cluster through the API removes NVKE's records, not the
  cluster.
- NVKE cannot reach adopted nodes until the operator moves each node's SPIRE
  agent to the SPIRE server the NVKE controller uses. For each node, one at a time,
  the operator:
  1. points the node's SPIRE agent at that server, with its trust bundle
  2. applies a `ClusterStaticEntry` on the cluster for nvke-agent, with the
     SPIFFE ID `spiffe://<trust domain>/host/<node ID>`, where the node ID is
     the one NVKE assigned at adoption, parented to the node's SPIRE agent. NVKE
     creates the same object from the `Machine` for nodes it builds
     ([machine_spire_entry_controller.go](https://github.com/dsx-ai-factory/nvke/blob/22574416f4a3c3aaaf4cb6c877fd142d869e4f4e/controller/internal/controllers/capi/machine_spire_entry_controller.go#L259)),
     but an adopted node has no `Machine`
  3. restarts nvke-agent, which reads its identity at startup.

## An adopted cluster in NVKE and Cluster API

Adoption creates these records and objects:

| Component | NVKE | Cluster API |
| --- | --- | --- |
| Cluster | A cluster record, marked adopted | A `Cluster` and its `NicoCluster` |
| Control-plane nodes | One node record per control-plane node, marked adopted | None |
| Worker node pools | Node pool and node records, as for any cluster | A `Machine` and `NicoMachine` for each worker NVKE provisions |

Compared with a cluster that NVKE creates:

| | Regular cluster | Adopted cluster |
| --- | --- | --- |
| Created by | NVKE, through `POST /clusters`, which provisions control-plane machines and runs `kubeadm init` | The operator. `POST /clusters/self-adopt` records it |
| Kubernetes upgrades | NVKE, through `PATCH /clusters/{clusterID}` with `controlPlaneKubernetesVersion` | The operator, outside NVKE. `PATCH` refuses `controlPlaneKubernetesVersion` |
| Control-plane size | Changed with `PATCH /clusters/{clusterID}` | Fixed at adoption. `PATCH` refuses a change |
| Certificate renewal, etcd key rotation, enabling etcd encryption or OIDC | NVKE | The operator |
| Control-plane node replacement, rollout, rebalancing and remediation | NVKE | None. The operator repairs its nodes |
| Recorded Kubernetes version | Follows NVKE upgrades | Stays at its value at adoption |
| Deletion | `DELETE /clusters/{clusterID}` tears it down | `DELETE /clusters/{clusterID}` removes NVKE's records and leaves the cluster running |
| Worker node pools | NVKE | NVKE |

## Future work: full self-management

Adoption is the first step toward NVKE managing the adopted cluster's control
plane like any other cluster's. That needs NICo machines that can run the
control plane of the cluster hosting NICo, which in turn needs them to boot without
the NICo DHCP and API services
([dsx-ai-factory/infra-controller#7568](https://github.com/dsx-ai-factory/infra-controller/issues/7568)).
Once that works, NVKE could replace the adopted control-plane nodes with NICo
ones and clear the cluster's adopted marker. That design is a separate ADR, to
be written after the infra-controller change. It covers lifting the
adopted-cluster guards, managing etcd membership, and the operator supplying
the cluster's current etcd encryption key in `etcd-encryption-key-<cluster ID>`.

## Options considered

- **Adopt the running cluster and leave its control plane to the operator
  (chosen):** gives the cluster an NVKE record and worker node pools
  without making its control plane depend on the NICo it hosts.
- **Read the cluster through a kubeconfig the operator supplies:** could adopt
  any cluster, but adoption only ever targets the controller's own cluster. It
  would also accept a kubeconfig for another cluster, and the operator would
  have to handle an admin credential.
- **Copy the cluster's record from the NVKE controller that created it:** keeps
  the full NVKE model. It only works while that controller still exists, and not
  for a cluster created outside NVKE. NVKE would also go back to replacing
  control-plane nodes through the NICo on the same cluster.
- **Adopt the cluster and upgrade its control plane in place through
  nvke-agent:** gives NVKE control-plane upgrades without replacing nodes, but
  adds a second upgrade path for a single cluster, while operators already
  upgrade these nodes with their own tooling.
