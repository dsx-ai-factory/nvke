# NVKE on Google Cloud with Cluster API Provider GCP

Use one Compute Engine VM to build NVIDIA Kubernetes Engine (NVKE) and run its management cluster. You can stop when the NVKE API responds, or use it to create a separate three-node workload cluster and install Cilium.

**Use an isolated project for this evaluation.** The setup incurs Google Cloud charges. The NVKE API accepts unauthenticated requests, the node agents use plaintext, and pods on the management VM can use its service account. Delete workload clusters before removing the management VM or its permissions.

Google Cloud is outside the [supported infrastructure providers](../../docs/operate/infrastructure-providers.md). This example sets `supportedInfraProviders` to `infra` so you can supply Cluster API manifests in the cluster request. The upstream Cluster API Provider GCP (CAPG) then creates the Google Cloud resources.

## Follow the guides in order

| Guide | Where to work | How to know you're done |
|---|---|---|
| 1. [Prepare the project and build NVKE](prepare.md) | Start on your workstation, then connect to the VM. | You can run `nvkectl` and have the images, agent archive, and OVN-Kubernetes packages. |
| 2. [Install the management plane and CAPG](capg-install.md) | On the management VM | The management node is `Ready`, CAPG is running, and `nvkectl get clusters` returns an empty list. |
| 3. [Create a workload cluster and install Cilium](tenant-create-cilium.md) | On the management VM, with cloud checks from your workstation | All three workload nodes are `Ready` and CoreDNS is running. |

When you're finished, [delete the workload cluster](tenant-create-cilium.md#delete-the-cluster) if you created one, then [remove the project resources](prepare.md#remove-the-project-resources).

## What has been tested

The [evaluation results](https://github.com/dsx-ai-factory/nvke/pull/2732) cover two separate runs. The management cluster used Kubernetes 1.37.2 and needed a workaround before the [bootstrap fix](https://github.com/dsx-ai-factory/nvke/pull/2719) merged. The workload cluster used Kubernetes 1.36.6 and Cilium 1.20.5. Neither run verified this entire sequence on a single revision. Check the versions in your checkout before choosing a Cilium release.

## Files used during installation

| File | What it changes |
|---|---|
| [short-hostname.sh](short-hostname.sh) | Sets a persistent hostname that fits in one DNS label for the site spec. |
| [ovs-bridge.sh](ovs-bridge.sh) | Moves the VM's uplink to an Open vSwitch bridge and attempts to restore the network if its checks fail. Read the [reconnection and recovery instructions](capg-install.md#move-the-network-interface-onto-an-open-vswitch-bridge) before running it. |
| [controller-capg-rbac.yaml](controller-capg-rbac.yaml) | Grants the NVKE controller's Kubernetes service account permission to manage CAPG resources. |
