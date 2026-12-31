# Adopt the management cluster

This page describes how to let the NVIDIA Kubernetes Engine (NVKE) controller adopt the management cluster it runs on, so that you can add worker node pools to it through the NVKE API.

Adoption records the running cluster in NVKE without rebuilding it. NVKE reads the control-plane nodes, the Kubernetes version and the pod and service networks from the cluster. A management plane adopts only the cluster it runs on, and only once. Worker nodes come from node pools whose machines are provisioned through NVIDIA Infra Controller (NICo).

You, the operator, own and manage the control plane. NVKE does not upgrade, renew certificates on, replace or delete an adopted control-plane node, and the API refuses any request that would:

- change the control plane's Kubernetes version
- turn on etcd encryption or OpenID Connect (OIDC)
- change the number of control-plane nodes or their NICo settings
- turn control-plane node recycling, scale-down or rebalancing back on
- delete an adopted node

## Before you begin

- You have completed [Install the management plane](install-management-plane.md), and `nvkectl get clusters` answers without an error.
- You have the NICo site ID and virtual private cloud (VPC) ID that the management cluster's workers come up in, from [Collect the NICo identifiers](provider-nico.md#collect-the-nico-identifiers). Workers in that VPC must reach the management cluster's Kubernetes API server.
- No upgrade of the management cluster's control plane is in progress. Adoption refuses a cluster whose control-plane kubelets run a version other than the one in `kube-system/kubeadm-config`.
- You can log in to every control-plane node as a user who can run `sudo`.
- You have `curl`, `jq`, `kubectl` and Helm on the install host, with `<CLUSTER_NAME>.kubeconfig`, the management cluster's kubeconfig from the bootstrap. You run every command on this page on the install host, from the root of the `nvke/` checkout at the release you installed. `nvkectl` has no command for adoption or for listing nodes, so this page calls the NVKE API directly.

## Set the variables

Export the values the commands on this page use, in the shell you run them from.

```bash
export CLUSTER_NAME=<CLUSTER_NAME>
export KUBECONFIG=<CLUSTER_KUBECONFIG>
export MANAGEMENT_ADDRESS=<MANAGEMENT_ADDRESS>
export API_URL="http://${MANAGEMENT_ADDRESS}:30080"
export NICO_SITE_ID=<NICO_SITE_ID>
export NICO_VPC_ID=<NICO_VPC_ID>
export CNI_VERSION=2.4.2
```

- `<CLUSTER_NAME>`: the management cluster's name.
- `<CLUSTER_KUBECONFIG>`: the management cluster's kubeconfig.
- `<MANAGEMENT_ADDRESS>`: the management cluster's API IP address. The NVKE API listens on port `30080`.
- `<NICO_SITE_ID>` and `<NICO_VPC_ID>`: the NICo site and VPC that NVKE creates worker machines in.
- `CNI_VERSION`: the version of the Container Network Interface (CNI) plugin the cluster runs, as `X.Y.Z`.

If API authentication is on, also export a JSON Web Token (JWT) named `TOKEN` from your identity provider, as described in [Secure the NVKE API](api-authentication.md).
Each `curl` command on this page sends the token with `${TOKEN:+-H "Authorization: Bearer ${TOKEN}"}`, which adds the header only when `TOKEN` is set.

## Turn on adoption

The controller serves `POST /api/clusters/self-adopt` only while the controller chart value `clusterSelfAdoptionEnabled` is `true`.

1. Set the value on the installed controller release.

   ```bash
   helm -n nvke-controller upgrade nvke-controller controller/deploy/charts/controller --reuse-values --set clusterSelfAdoptionEnabled=true --wait
   ```

   `--reuse-values` keeps every value the install set. The controller restarts with the new value, and `--wait` returns once it is ready. Run it from the checkout at the release you installed, so the chart matches the running one.

2. Check that the NVKE API answers again.

   ```bash
   curl -sS "${API_URL}/healthz"
   ```

   The output is `{"status":"ok"}`.

## Adopt the cluster

1. Request the adoption.

   ```bash
   curl -sS -X POST ${TOKEN:+-H "Authorization: Bearer ${TOKEN}"} -H 'Content-Type: application/json' -d @- "${API_URL}/api/clusters/self-adopt" <<EOF
   {
     "name": "${CLUSTER_NAME}",
     "nico": {"siteID": "${NICO_SITE_ID}", "vpcID": "${NICO_VPC_ID}"},
     "cniPlugin": "ovn-kubernetes",
     "cniVersion": "${CNI_VERSION}",
     "etcdEncrypted": true
   }
   EOF
   ```

   - `name`, `nico.siteID` and `nico.vpcID` are required. `nico.orgID` is optional, and NVKE only records it.
   - `cniPlugin` and `cniVersion` name the CNI the cluster runs. Workers install the same CNI.
   - `etcdEncrypted` is required: whether the cluster encrypts Secrets in etcd. Use the value of `cluster.etcdEncryption` in the site spec you bootstrapped with.

   The command prints the adopted cluster. If the API refuses the request, the response is an error whose message names the reason.

2. Export the adopted cluster's ID.

   ```bash
   export CLUSTER_ID="$(curl -sS ${TOKEN:+-H "Authorization: Bearer ${TOKEN}"} "${API_URL}/api/clusters?name=${CLUSTER_NAME}" | jq -r '.clusters[0].id')"
   echo "${CLUSTER_ID}"
   ```

3. List the adopted nodes.

   ```bash
   curl -sS ${TOKEN:+-H "Authorization: Bearer ${TOKEN}"} "${API_URL}/api/nodes?clusterID=${CLUSTER_ID}" | jq -r '.nodes[] | [.id, .name, .ip, .conditions.adopted.status, .conditions.nodeAgentReady.status] | @tsv'
   ```

   Each control-plane node is listed with `adopted` set to `True`. The first column is the node ID that NVKE assigned, and the third is the node's IP address. `nodeAgentReady` is not `True` yet: NVKE cannot reach a node until you connect it to the management plane's SPIRE server.

## Connect the nodes to the management plane's SPIRE server

NVKE reaches each node through `nvke-agent`, which proves its identity with a SPIFFE ID that the management plane's SPIRE server issues. The control-plane nodes' SPIRE agents still point at the SPIRE server that ran in the seed cluster during the bootstrap, which no longer exists. For each node, you register `nvke-agent`'s identity under the node ID that NVKE assigned, point the node's SPIRE agent at the management plane's SPIRE server, and restart `nvke-agent`.

### Read the SPIRE server's settings

1. Read the trust domain of the management plane's SPIRE server.

   ```bash
   export TRUST_DOMAIN="$(kubectl -n spire-server get configmap spire-server -o jsonpath='{.data.server\.conf}' | jq -r .server.trust_domain)"
   echo "${TRUST_DOMAIN}"
   ```

   The output is the SPIFFE trust domain from your site spec.

2. Save the server's trust bundle.

   ```bash
   kubectl -n spire-server exec spire-server-0 -c spire-server -- /opt/spire/bin/spire-server bundle show > ../spire-bundle.pem
   ```

### Read each node's TPM thumbprint

Log in to each control-plane node, at the IP address in the node list, and read its TPM endorsement key thumbprint.

```bash
sudo get_tpm_pubhash
```

The output is 64 lowercase hex digits, the same thumbprint you recorded for the node in `hosts.csv` for the bootstrap. If the command reports `device or resource busy`, the SPIRE agent is using the TPM for an attestation attempt. Run it again. Note each thumbprint next to the node's ID from the node list.

### Register each node

On the install host, do these steps for each node.

1. Export the node's ID and thumbprint.

   ```bash
   export NODE_ID=<NODE_ID>
   export EK_HASH=<EK_HASH>
   ```

   `<NODE_ID>` is the node's ID, the first column of the node list. `<EK_HASH>` is the thumbprint you read on that node.

2. Register `nvke-agent`'s identity on the node.

   ```bash
   kubectl apply -f - <<EOF
   apiVersion: spire.spiffe.io/v1alpha1
   kind: ClusterStaticEntry
   metadata:
     name: adopted-${NODE_ID}
     labels:
       nvke.nvidia.com/managed-by: machine-spire-entry-controller
   spec:
     className: spire-mgmt-spire
     spiffeID: spiffe://${TRUST_DOMAIN}/host/${NODE_ID}
     parentID: spiffe://${TRUST_DOMAIN}/spire/agent/tpm/${EK_HASH}
     selectors: ["unix:uid:0"]
   EOF
   ```

   Keep the `nvke.nvidia.com/managed-by` label and the `spire-mgmt-spire` class. The NVKE controller admits a node's TPM for attestation from an entry that has both, and it keeps the entry while the node has an NVKE record. The `host/<NODE_ID>` ID is the one `nvke-agent` uses while the controller chart value `nodeAgent.tlsJwt.enabled` is `false`, its default.

3. Check that the controller admitted the thumbprint.

   ```bash
   kubectl -n spire-server get configmap tpm-pubhashes -o jsonpath='{.data}' | grep -c "${EK_HASH}"
   ```

   The output is `1`. It can take a minute to appear.

4. Copy `../spire-bundle.pem` to the node as `/tmp/spire-bundle.pem`, for example with `scp`.

### Move each node's SPIRE agent

Log in to each node, one at a time, and do these steps on it.

1. Export the values the next commands use. `MANAGEMENT_ADDRESS` and `TRUST_DOMAIN` are the same values as on the install host. `<NODE_ID>` is this node's ID from the node list.

   ```bash
   export MANAGEMENT_ADDRESS=<MANAGEMENT_ADDRESS>
   export TRUST_DOMAIN=<TRUST_DOMAIN>
   export NODE_ID=<NODE_ID>
   ```

2. Point the SPIRE agent at the management plane's SPIRE server and make it attest again.

   ```bash
   sudo systemctl stop spire-agent
   sudo rm -f /var/lib/spire-agent/agent-data.json
   sudo install -m 0644 /tmp/spire-bundle.pem /etc/nke/trust-bundle.pem
   sudo sed -i -e "s|^SPIRE_SERVER_ADDRESS=.*|SPIRE_SERVER_ADDRESS=${MANAGEMENT_ADDRESS}|" -e "s|^SPIRE_SERVER_PORT=.*|SPIRE_SERVER_PORT=30440|" -e "s|^SPIRE_TRUST_DOMAIN=.*|SPIRE_TRUST_DOMAIN=${TRUST_DOMAIN}|" /etc/nke/spire.env
   sudo systemctl restart nvke-spire-configure
   sudo systemctl start spire-agent
   ```

   Removing `agent-data.json` drops the identity the seed cluster's SPIRE server issued, so the agent attests with its TPM again. `nvke-spire-configure` renders `/etc/spire-agent/agent.conf` again from `/etc/nke/spire.env` and `/etc/nke/trust-bundle.pem`. The management plane's SPIRE server listens on NodePort 30440 on every control-plane node.

3. Wait until the SPIRE agent holds the node's identity.

   ```bash
   sudo spire-agent api fetch x509 -socketPath /tmp/spire-agent/public/api.sock | grep "spiffe://${TRUST_DOMAIN}/host/${NODE_ID}"
   ```

   The command prints the SPIFFE ID once the agent has attested. If it prints nothing, wait a few seconds and run it again. `journalctl -u spire-agent` shows attestation errors.

4. Restart `nvke-agent`, which reads its identity when it starts.

   ```bash
   sudo systemctl restart nvke-agent
   ```

When every node is done, list the nodes again on the install host, as in [Adopt the cluster](#adopt-the-cluster). Each node's `nodeAgentReady` reads `True` within a few minutes.

## Verify

1. Check that every adopted node is ready.

   ```bash
   curl -sS ${TOKEN:+-H "Authorization: Bearer ${TOKEN}"} "${API_URL}/api/nodes?clusterID=${CLUSTER_ID}" | jq -r '.nodes[] | [.name, .conditions.adopted.status, .conditions.nodeAgentReady.status] | @tsv'
   ```

   Every row reads `True` in both columns.

2. Check that `nvkectl` lists the cluster.

   ```bash
   nvkectl get clusters
   ```

   The output lists the cluster by its name, `${CLUSTER_NAME}`.

## Remove the cluster from NVKE

Deleting an adopted cluster removes NVKE's records of it and its Cluster API objects. The cluster and its control-plane nodes keep running.

1. Delete every worker node pool, as described in [Delete a node pool](../workload-clusters/node-pools.md#delete-a-node-pool). NVKE refuses to delete an adopted cluster that still has node pools, with `409`.

2. Delete the cluster.

   ```bash
   nvkectl delete cluster "${CLUSTER_NAME}"
   ```

3. Delete the SPIRE entries you created for the nodes. NVKE does not delete them when no other cluster has nodes.

   ```bash
   kubectl get clusterstaticentries -o name | grep '/adopted-' | xargs -r kubectl delete
   ```

## Next steps

- [Manage node pools](../workload-clusters/node-pools.md) to add worker node pools to the management cluster, with `${CLUSTER_NAME}` as the cluster. NVKE provisions the workers from NICo in the site and VPC you named at adoption.
- [Observe NVKE and its clusters](observe.md) to watch the adopted cluster's nodes.
