# NVKE on Google Cloud with Cluster API Provider GCP

These guides help you try NVIDIA Kubernetes Engine (NVKE) on Google Cloud. They're for developers who want a working NVKE environment in a cloud project, to see how NVKE creates and manages clusters or to develop against it. You'll build NVKE from source and run its management cluster on a single VM. If you continue, you'll use it to create a three-node workload cluster and install Cilium.

**This is a development setup, not a production deployment.** Google Cloud isn't one of NVKE's [supported infrastructure providers](../../docs/operate/infrastructure-providers.md). To stay small, the setup leaves out protections that a real installation needs: the NVKE API accepts unauthenticated requests, the node agents use plaintext, and pods on the management VM can use its service account. Use an isolated project, and remove the resources when you're done, because they incur Google Cloud charges while they exist. For a production installation, start with [Plan your installation](../../docs/operate/plan-installation.md).

NVKE reaches Google Cloud through the upstream Cluster API Provider GCP (CAPG). You include CAPG's manifests in the cluster request, and CAPG creates the VMs and the load balancer.

## Follow the guides in order

| Guide | Where to work | How to know you're done |
|---|---|---|
| 1. [Prepare the project and build NVKE](prepare.md) | Start on your workstation, then connect to the VM. | You can run `nvkectl` and have the images, agent archive, and OVN-Kubernetes packages. |
| 2. [Install the management plane and CAPG](capg-install.md) | On the management VM | The management node is `Ready`, CAPG is running, and `nvkectl get clusters` returns an empty list. |
| 3. [Create a workload cluster and install Cilium](tenant-create-cilium.md) | On the management VM, with cloud checks from your workstation | All three workload nodes are `Ready` and CoreDNS is running. |

When you're finished, [delete the workload cluster](tenant-create-cilium.md#delete-the-cluster) if you created one, then delete the Google Cloud resources that [the first guide](prepare.md) created.

## Files used during installation

| File | What it changes |
|---|---|
| [short-hostname.sh](short-hostname.sh) | Sets a persistent hostname that fits in one DNS label for the site spec. |
| [ovs-bridge.sh](ovs-bridge.sh) | Moves the VM's uplink to an Open vSwitch bridge and attempts to restore the network if its checks fail. Read the [reconnection and recovery instructions](capg-install.md#move-the-network-interface-onto-an-open-vswitch-bridge) before running it. |
| [controller-capg-rbac.yaml](controller-capg-rbac.yaml) | Grants the NVKE controller's Kubernetes service account permission to manage CAPG resources. |
