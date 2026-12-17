# NVKE on Google Cloud with Cluster API Provider GCP

These guides help you try NVIDIA Kubernetes Engine (NVKE) on Google Cloud. They're for developers who want a working NVKE environment in a cloud project, to see how NVKE creates and manages clusters or to develop against it. You'll build NVKE from source and run its management cluster on a single VM. If you continue, you'll use it to create a three-node workload cluster and install Cilium.

**This is a development setup, not a production deployment.** Google Cloud isn't one of NVKE's [supported infrastructure providers](../../docs/operate/infrastructure-providers.md). To stay small, the setup leaves out protections that a real installation needs: the NVKE API accepts unauthenticated requests, the node agents use plaintext, and pods on the management VM can use its service account. Use an isolated project, and remove the resources when you're done, because they incur Google Cloud charges while they exist. For a production installation, start with [Plan your installation](../../docs/operate/plan-installation.md).

NVKE reaches Google Cloud through the upstream Cluster API Provider GCP (CAPG). You include CAPG's manifests in the cluster request, and CAPG creates the workload cluster's network, VMs, and load balancer.

## Assumptions & Tradeoffs

The diagram shows the layout these guides build, once a workload cluster exists. The addresses are the guides' example values.

```mermaid
flowchart LR
    you["You, on your workstation"]
    gce["Compute Engine API"]

    subgraph vpc["Management network, subnet 10.90.0.0/24: private addresses only, outbound through Cloud NAT"]
        subgraph vm["Management VM, 10.90.0.2"]
            cli["Your shell: nvkectl, kubectl, helm"]
            subgraph mgmt["Management cluster"]
                api["NVKE API and controller"]
                capg["Cluster API and CAPG"]
            end
        end
    end

    subgraph wlvpc["Workload cluster's network, subnet 10.91.0.0/24: created by CAPG, outbound through its own Cloud NAT"]
        subgraph wl["Workload cluster"]
            cp["Control-plane VM: Kubernetes API, node agent"]
            workers["Two worker VMs: node agent"]
            lb["Internal load balancer: not used as the API endpoint"]
        end
    end

    you -- "SSH through IAP" --> cli
    cli --> api
    capg -- "creates the network and VMs" --> gce
    vpc -- "VPC Network Peering" --- wlvpc
    api -- "gRPC, port 15005" --> wl
    cli -- "port 6443" --> cp
```

The guides make the following assumptions and tradeoffs. If one doesn't work for you, expect to adapt the steps.

- **Development, not production.** You want an environment to try NVKE or to develop against it. The setup leaves out the protections described at the top of this page, and nothing in it is redundant.
- **Machine sizes.** The management VM is an `e2-standard-8` with a 200 GB disk. Each workload node is an `e2-standard-4` with a 50 GB disk. All of them run Ubuntu 24.04. The guides don't cover other machine types or images, or give a minimum size.
- **An isolated project that you control.** You can create networks and service accounts and change the project's IAM policy. The management VM's service account gets two project-level roles, and two more while a workload cluster exists, so don't use a project that other teams share.
- **No public addresses.** You reach the management VM through an Identity-Aware Proxy (IAP) tunnel and run `nvkectl`, `kubectl`, and `helm` there. The VMs reach the internet through Cloud NAT.
- **NVKE built from source.** You clone the repository on the management VM and build the CLI, the node agent, and the images there. The guides don't use released artifacts.
- **Nodes prepared at first boot.** Workload nodes start from the stock Ubuntu image and install what they need from a script in the cluster request. While it boots, each node needs internet access and the management VM. There is no prebuilt node image.
- **Cilium on the workload cluster.** You create the cluster with `cniPlugin: none` and install Cilium yourself. The management cluster uses OVN-Kubernetes.
- **A network for each workload cluster.** CAPG creates a VPC network for the workload cluster and deletes it with the cluster. You connect it to the management VM's network with VPC Network Peering, and CAPG needs two more project-level roles to create it. The guides don't cover a cluster in the management VM's network, Shared VPC, or a VPN.
- **The control-plane node is the API endpoint.** NVKE sets the workload cluster's API endpoint to the control-plane VM's private address on port 6443. CAPG still creates an internal load balancer, but nothing uses it. The cluster has one control-plane node, and the guides don't cover replacing it.
- **GPU clusters that need a capacity reservation aren't supported yet.** The CAPG release these guides install can't set a machine's reservation affinity, so a workload node can't name the Compute Engine reservation that holds its GPU capacity. [CAPG issue 1579](https://github.com/kubernetes-sigs/cluster-api-provider-gcp/issues/1579) tracks adding that field. The workload guide [outlines a GPU node pool](tenant-create-cilium.md#add-a-gpu-node-pool) for capacity that needs no reservation named.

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
