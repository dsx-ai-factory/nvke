# Create a workload cluster

This page describes how to create an NVIDIA Kubernetes Engine (NVKE) workload cluster for a customer with `nvkectl`, watch it until its nodes are ready, change its day-2 settings, and delete it. You create workload clusters after you configure the infrastructure provider, and before you give the customer access.

## Before you begin

- You have completed [Install the management plane](../operate/install-management-plane.md) and [Configure an infrastructure provider: NICo](../operate/provider-nico.md).
- `nvkectl` points at your management plane, set with `nvkectl config set-site`, and `nvkectl get providers` reports the `nico` row as `CONFIGURED`. If you turned on API authentication, `nvkectl` uses an OpenID Connect (OIDC) kubeconfig, as described in [Secure the NVKE API](../operate/api-authentication.md). `nvkectl get providers` reads the management cluster's Kubernetes API with that kubeconfig, which the bootstrap does not configure to accept tokens from your identity provider, so the command fails. Check the provider with the management cluster's admin kubeconfig instead:

  ```bash
  kubectl --kubeconfig <CLUSTER_NAME>.kubeconfig -n capnico-system get deploy,secret
  ```

  The Deployment `controller-manager` shows all replicas ready, and the Secret `nico-credentials` is listed. `<CLUSTER_NAME>` is the management cluster's name.
- You have the NVIDIA Infra Controller (NICo) identifiers listed in [Collect the NICo identifiers](../operate/provider-nico.md#collect-the-nico-identifiers): the organization, site and virtual private cloud (VPC) IDs, the instance type IDs, the VPC prefix or subnet IDs, and optionally SSH key group IDs.
- The releases you plan to use exist on the management cluster. The control plane names a cluster release and each node pool names a node pool release. List them with `nvkectl get clusterreleases` and `nvkectl get nodepoolreleases`.
- If the cluster has more than one control-plane node, you have an unused, routable IPv4 address on the control-plane network for the Kubernetes API virtual IP address (VIP), or an endpoint that you operate yourself, such as a load balancer, to set as `controlPlaneEndpoint`.
- If you set `controlPlaneEndpoint`, the endpoint exists before you create the cluster. It forwards TCP connections to port 6443 of each control-plane node whose API server is ready, and it reaches the first control-plane node while NVKE creates the cluster. Each node of the cluster and the NVKE controller can reach the endpoint. NVKE does not resolve or call the endpoint when it accepts the request, so a wrong host or port shows only when the first control-plane node starts.
- `curl` and `jq` are installed, for the REST calls on this page.

## Write the cluster spec

The cluster spec is a YAML file that describes the cluster, its control plane and its initial worker node pools. Its fields are those of the `CreateClusterRequest` in the NVKE REST API reference, and `nvkectl` rejects any field the schema does not define.

1. Write the spec and save it as `cluster.yaml`.

   ```yaml
   name: <WORKLOAD_CLUSTER>
   controlPlaneKubernetesVersion: <K8S_VERSION>
   cniPlugin: ovn-kubernetes
   etcdEncrypted: true
   controlPlaneVIP: <API_VIP>
   network:
     podCIDR: 192.168.0.0/16
     serviceCIDR: 10.96.0.0/12
   nico:
     orgID: <NICO_ORG_ID>
     siteID: <NICO_SITE_ID>
     vpcID: <NICO_VPC_ID>
   controlPlaneConfig:
     desiredCount: 3
     maxSurge: 1
     systemReservedMemory: 16Gi
     nico:
       instanceTypePreference:
         - <CP_INSTANCE_TYPE_ID>
       vpcPrefixIDs:
         - <VPC_PREFIX_ID>
       sshKeyGroupIDs:
         - <SSH_KEY_GROUP_ID>
       release: <CP_RELEASE>
   nodePools:
     - name: gpu-workers
       nodeNamePrefix: w
       desiredNodeCount: 2
       nico:
         instanceTypeID: <WORKER_INSTANCE_TYPE_ID>
         vpcPrefixIDs:
           - <VPC_PREFIX_ID>
         sshKeyGroupIDs:
           - <SSH_KEY_GROUP_ID>
         release: <WORKER_RELEASE>
   ```

   - `<WORKLOAD_CLUSTER>`: a lowercase DNS label of at most 55 characters, unique on the management plane, such as `example-customer-a`. Node names are built from it.
   - `<K8S_VERSION>`: the Kubernetes version as `X.Y.Z` with no leading `v`, such as `1.36.3`. Use a version your releases' node images carry; see [Supported platforms and versions](../overview/supported-platforms.md).
   - `<API_VIP>`: the Kubernetes API VIP. It must be outside the pod and service CIDRs.
   - `<NICO_ORG_ID>`, `<NICO_SITE_ID>` and `<NICO_VPC_ID>`: your NICo organization ID, and the site and VPC IDs. Every NICo ID in the spec except the organization ID is a UUID.
   - `<CP_INSTANCE_TYPE_ID>` and `<WORKER_INSTANCE_TYPE_ID>`: NICo instance type IDs. `instanceTypePreference` is a required, ordered list: add more IDs after the first as fallbacks.
   - `<VPC_PREFIX_ID>`: a NICo VPC prefix ID. On a site without native networking, use `subnetIDs` with subnet IDs instead. Each `nico` object takes exactly one of the two.
   - `<SSH_KEY_GROUP_ID>`: a NICo SSH key group for node access. Optional; omit `sshKeyGroupIDs` to add none.
   - `<CP_RELEASE>`: the name of a cluster release. `<WORKER_RELEASE>`: the name of a node pool release.

2. Review the settings that are fixed at creation.

   | Field | Default | Notes |
   |---|---|---|
   | `cniPlugin` | `ovn-kubernetes` | `cniVersion` defaults to `2.4.2`, the version the node image carries. |
   | `etcdEncrypted` | None, required | Encrypts etcd at rest. You can turn encryption on later, but not off. |
   | `controlPlaneVIP` | None | Without a VIP or a `controlPlaneEndpoint`, the API endpoint is the first control-plane node's IP. By default, `desiredCount` must be `1`, and you cannot later scale the control plane above one node, upgrade it or replace its nodes. The [development override](#change-cluster-settings-after-creation) permits those operations without either. Recreate the cluster to add a VIP. |
   | `controlPlaneEndpoint` | None | An API endpoint that NVKE does not manage, in place of `controlPlaneVIP`. Set `type` to `External`, which is the only type, and give `external.host` and, if it is not `6443`, `external.port`. The host is a lowercase DNS name, or an IPv4 address that is unicast, not loopback or link-local, and outside the pod and service CIDRs. NVKE gives `host:port` to kubeadm as the control-plane endpoint, adds the host to the API server certificate and runs no `kube-vip`. The cluster can scale, upgrade and replace control-plane nodes as with a VIP. A request with both fields is rejected, and the endpoint cannot change after creation. [Before you begin](#before-you-begin) says what the endpoint must do, and the example after this table shows the form. |
   | `network.podCIDR` | `192.168.0.0/16` | Private IPv4 CIDRs, comma-separated, each `/12` to `/23`. Needs one `/24` for every node in the request, plus one. |
   | `network.serviceCIDR` | `10.96.0.0/12` | Private IPv4, `/12` to `/24`. |
   | `nico.orgID`, `siteID`, `vpcID` | None, required | Fixed for the life of the cluster. |

   The network cannot be changed after creation.

   To use an endpoint that you operate yourself, such as a load balancer, replace the `controlPlaneVIP` line of the spec with a `controlPlaneEndpoint` object:

   ```yaml
   controlPlaneEndpoint:
     type: External
     external:
       host: api.tenant-a.example.internal
       port: 6443
   ```

   The response of the create request and `GET /api/clusters/<CLUSTER_ID>` return the endpoint as `controlPlaneEndpoint`, with its `type` and the resolved `host` and `port`.

3. Review the control-plane and node pool settings.

   | Field | Default | Notes |
   |---|---|---|
   | `controlPlaneConfig.desiredCount` | None, required | Number of control-plane nodes. Use an odd number so that etcd keeps a quorum. More than one requires `controlPlaneVIP` or `controlPlaneEndpoint` unless the controller enables the development override described below. Exactly two is excluded from automatic certificate renewal: create the cluster with one, or three or more. An existing two-node cluster cannot scale down to one and must be scaled to three or more. |
   | `controlPlaneConfig.maxSurge` | `0` | Extra control-plane nodes allowed during a rollout: `0` or `1`. |
   | `controlPlaneConfig.systemReservedMemory` | `16Gi` | Memory the kubelet reserves for system daemons. |
   | `controlPlaneConfig.nodeLabels` | None | Labels applied to each control-plane node after it joins. Set at creation; updating them is not supported, see [Preview status and known limitations](../overview/preview-status.md#workload-clusters-and-node-pools). Control-plane nodes take no custom taints. |
   | `nico.configProfile` (control plane or node pool) | None | Optional. Without one, the nodes run no config profile hooks. |
   | `nodePools[].nodeNamePrefix` | None, required | Node names are `<WORKLOAD_CLUSTER>-<nodeNamePrefix>-<NNNN>` and must fit in 63 characters. |
   | `nodePools[].systemReservedMemory` | `16Gi` | `kubeReservedMemory` defaults to `2Gi`. |
   | `nodePools[].nico.diskSelectionStrategy` | `smallest` | The disk the OS is installed on: `smallest` or `largest`. |

   Node pools also take `recycleBudget` and `autoModeDisabled`, and accept `nodeLabels` and `nodeTaints`, which are applied to each node when it joins. [Manage node pools](node-pools.md) describes them. You can create the cluster with no `nodePools` and add pools later.

## Create the cluster

1. Create the cluster from the spec.

   ```bash
   nvkectl create cluster -f cluster.yaml
   ```

   The command prints `Cluster "<WORKLOAD_CLUSTER>" created (id: <CLUSTER_ID>)` and returns before provisioning finishes. `-f -` reads the spec from standard input.

   If the request is invalid, the command prints the API's error and creates nothing. Common causes are a duplicate name, a missing `nico.orgID`, `siteID` or `vpcID`, a missing control-plane `release`, `maxSurge` above `1`, a pod CIDR too small for the nodes, and a VIP inside the pod or service CIDR.

   The API does not check release names at creation. A name with no matching release fails when the first node provisions.

The equivalent REST call sends the same fields as JSON to `POST /api/clusters`. Here `cluster.json` is `cluster.yaml` converted to JSON:

```bash
curl -X POST http://<MANAGEMENT_ADDRESS>:30080/api/clusters \
  -H "Content-Type: application/json" \
  --data @cluster.json
```

`<MANAGEMENT_ADDRESS>` is the management cluster's API VIP, or the node IP of a single-node management cluster. If API authentication is on, add `-H "Authorization: Bearer <TOKEN>"` to each `curl` command that calls `/api/`, where `<TOKEN>` is a JSON Web Token (JWT) from your identity provider, as described in [Secure the NVKE API](../operate/api-authentication.md). The API returns `201` with the new cluster, or `400` with a `message`.

## Watch it come up

1. Check the cluster's status.

   ```bash
   nvkectl get clusters <WORKLOAD_CLUSTER>
   ```

   `STATUS` reads `Provisioning`, then `Provisioned`. The `ID` column holds `<CLUSTER_ID>`, which REST calls use.

   | `STATUS` | Meaning |
   |---|---|
   | `Provisioning` | NVKE is requesting machines from NICo and forming the cluster. |
   | `Provisioned` | The first control-plane node ran `kubeadm init` and the Container Network Interface (CNI) plugin is installed. The other nodes join after this. This is provisioning state, not certificate-maintenance health. |
   | `ProvisioningFailed` | Provisioning stopped. The `provisioning` condition's message gives the cause. |
   | `Updating` | A day-2 operation is running, a failed certificate renewal retained the cluster mutation lock (`conditions.updateInProgress.type=certificate_renewal` with `conditions.certificateRenewal.state=failed`), or a failed etcd key rotation retained it (`conditions.updateInProgress.type=etcd_key_rotation` with `conditions.etcdKeyRotation.state=failed`, or `state=running` while the workflow named by `conditions.etcdKeyRotation.workflowID` is no longer open). A retained lock needs operator recovery, not just waiting for `Provisioned`: [ownership-checked recovery](../../controller/docs/certificate-renewal.md#status-and-failure-handling) for a certificate renewal, or [phase-aware recovery](../../controller/docs/etcd-encryption-key-rotation.md#phase-aware-recovery) for an etcd key rotation. |
   | `Upgrading`, `Recycling` | A day-2 operation is running. |
   | `UpdateFailed` | The last day-2 operation failed. |
   | `Deleting` | The cluster is being deleted. |

   Inspect `conditions.certificateRenewal.state`, its `phase` and `message`, and `nextCertRenewalDue` even on `Provisioned` clusters. A failed renewal that released its lock can still show `Provisioned`; automatic retry waits for the due time and the one-hour failure backoff. A `two-control-plane-voters` refusal also requires `controlPlaneConfig.desiredCount` of at least `3`. See [Check workload clusters and node pools](../operate/observe.md#check-workload-clusters-and-node-pools) for the checks and [Status and failure handling](../../controller/docs/certificate-renewal.md#status-and-failure-handling) for recovery.

2. If the status stays `Provisioning`, read the condition messages.

   ```bash
   nvkectl get clusters <WORKLOAD_CLUSTER> -o yaml
   ```

   Each provisioning condition under `conditions` has a `status`, a `lastTransitionTime` and a `message`. NVKE keeps waiting for a control-plane machine that does not become ready, so a NICo instance type without capacity shows as a cluster that stays in `Provisioning`. See [Troubleshoot](../operate/troubleshoot.md).

3. Check the node pools.

   ```bash
   nvkectl get nodepools --cluster <WORKLOAD_CLUSTER>
   ```

   Each pool's `STATUS` reads `Provisioned` once the cluster is provisioned. Its nodes can still be joining.

## Verify

1. List the cluster's nodes and their Kubernetes readiness.

   ```bash
   curl -s "http://<MANAGEMENT_ADDRESS>:30080/api/nodes?clusterName=<WORKLOAD_CLUSTER>" \
     | jq -r '.nodes[] | [.name, .controlPlane, .conditions.kubernetesReady.status] | @tsv'
   ```

   The output has one line for each control-plane node and each worker, and every line ends in `True`. The count of control-plane lines (`true` in the second column) equals `controlPlaneConfig.desiredCount`.

2. Check the cluster's status.

   ```bash
   nvkectl get clusters <WORKLOAD_CLUSTER>
   ```

   `STATUS` reads `Provisioned`.

## Change cluster settings after creation

You change three cluster settings after creation with `nvkectl patch cluster`, which sends a patch document in YAML or JSON to `PATCH /api/clusters/<CLUSTER_ID>`. Fields you leave out keep their values.

| Field | Effect | Reversible |
|---|---|---|
| `enableEtcdEncryption: true` | Encrypts etcd at rest on a cluster created with `etcdEncrypted: false`. | No. `false` is rejected. |
| `enableOidc: true` | Configures the cluster's Kubernetes API server to accept OIDC tokens for the NVKE management plane's identities. | No. `false` is rejected. |
| `enableCPNodeRecycling` | When `true`, control-plane upgrades and configuration changes replace control-plane nodes automatically. When `false`, the default, nodes that need replacement are reported as pending and wait for you. | Yes. |

`enableEtcdEncryption` and `enableOidc` start a rollout across the control-plane nodes, one node at a time. Both require a cluster in `Provisioned` state. Only one operation runs at a time: while one runs, `STATUS` reads `Updating` and every other `PATCH` returns `409` with a message that names the running operation. You cannot combine the two in one request, or combine either with a Kubernetes version change.

1. Apply the change. For example, to turn on etcd encryption:

   ```bash
   nvkectl patch cluster <WORKLOAD_CLUSTER> --patch 'enableEtcdEncryption: true'
   ```

   The command prints `Cluster "<WORKLOAD_CLUSTER>" patched (id: <CLUSTER_ID>)` and returns before the rollout finishes. Use `--patch 'enableOidc: true'` or `--patch 'enableCPNodeRecycling: true'` for the other settings, or `--patch-file` to read the document from a file.

2. Wait for `STATUS` to return to `Provisioned`.

   ```bash
   nvkectl get clusters <WORKLOAD_CLUSTER>
   ```

   After etcd encryption, `nvkectl get clusters <WORKLOAD_CLUSTER> -o yaml` shows `etcdEncrypted: true`. If `STATUS` reads `UpdateFailed`, send the same patch again to retry.

`enableOidc` requires Kubernetes 1.30.0 or later and turns on the shared OIDC provider that the `nvkeOIDCAuth` chart values configure. The install in [Run NVKE end to end on one machine](../get-started/local-site.md) configures it for the management cluster's SPIRE server and sets `nvkeOIDCAuth.enabled` to `false`, so new clusters start without it and the `enableOidc` patch is accepted. Try `enableOidc` on one cluster before you rely on it. [Configure OIDC for workload clusters](oidc.md) describes the shared provider, and the fleet-wide providers that a cluster gets only at creation.

The same `PATCH` also takes `controlPlaneKubernetesVersion`, to upgrade the control plane, as described in [Upgrade a workload cluster's Kubernetes version](upgrade.md), and `controlPlaneConfig`, to change the control-plane node count or release. An upgrade, a node count above one and a release change each require `controlPlaneVIP` or `controlPlaneEndpoint` by default.

A dedicated development NVKE controller can set
`allowControlPlaneWithoutVIP: true` in its controller configuration file.
For a Helm installation, set the chart value of the same name. This setting
permits creation, scale-up, upgrades, rollout, remediation and node replacement
without a VIP or a `controlPlaneEndpoint` for every cluster the controller
manages. The default is false.
API requests and responses keep their existing format.

Without a VIP or a `controlPlaneEndpoint`, kubeadm uses the initializing
node's IP as the API endpoint.
Replacing that node can break API access and later node joins. This override
does not provide endpoint failover. Quorum, health and deletion protections
still apply. A supplied VIP still receives normal address validation.

After setting `allowControlPlaneWithoutVIP` back to `false` and restarting
the NVKE controller, the controller blocks new restricted API requests and
new no-VIP surge creation. It does not cancel accepted rollout work.
A rollout that passes the existing health checks can still
enqueue teardown when surge capacity is already satisfied or
`controlPlaneConfig.maxSurge` is `0`.

To pause new surge and teardown actions in control-plane rollouts, set the
cluster's `enableCPNodeRecycling` field to `false`:

```bash
nvkectl patch cluster <WORKLOAD_CLUSTER> --patch 'enableCPNodeRecycling: false'
```

Already-enqueued teardown workflows may still finish.

### Control-plane node removal

Before NVKE removes a control-plane node, it evicts the pods of the node with the eviction rules in [Manage node pools](node-pools.md#replace-a-node). If the drain cannot complete, NVKE tries again within 5 minutes after each failed attempt, with no time limit. For example, a PodDisruptionBudget can refuse an eviction. NVKE does not wait for a pod that is more than 5 minutes after its deletion timestamp.

NVKE force-deletes the pods of a control-plane node only if one of these is true:

- The delete request has `"forceUnreachable": true`.
- NVKE accepted a delete request, a scale-down or a remediation for the node. When NVKE accepted or started the removal, the `kubernetesReady` or `nodeAgentReady` condition of the node was not `True`.
- The removal of the node stopped, and NVKE started it again.
- An etcd key rotation removes the node because the node is lost.

In these removals, NVKE deletes all pods on the node if their eviction does not complete in 100 seconds or stops because of an error.

## Delete a workload cluster

1. Delete the cluster.

   ```bash
   nvkectl delete cluster <WORKLOAD_CLUSTER>
   ```

   The command asks for no confirmation. It prints `Cluster "<WORKLOAD_CLUSTER>" deletion started (id: <CLUSTER_ID>)` and returns. The REST equivalent is `DELETE /api/clusters/<CLUSTER_ID>`, which returns `202`. You can delete a cluster in any state, including while it provisions or upgrades.

2. Wait for the cluster to disappear.

   ```bash
   nvkectl get clusters
   ```

   The cluster shows `Deleting` until teardown finishes, then is no longer listed.

Deletion removes the node pools and nodes, the cluster's etcd encryption key, its Cluster API objects and its records on the management plane. For each node, NVKE makes a best-effort `kubeadm reset`, then deletes the node's Cluster API machine, which releases the NICo instance back to NICo. A failed reset does not stop the deletion. The cluster stays listed until every machine is released. What happens to the hardware after release is decided by NICo, not NVKE.

If teardown fails, the cluster stays in `Deleting` and its `deleting` condition message starts with `Workflow failed:`. See [Troubleshoot](../operate/troubleshoot.md).

## Next steps

- [Access a workload cluster](access.md) to get the kubeconfig and hand the cluster to the customer.
- [Manage node pools](node-pools.md) to add, scale or remove node pools.
