# NVKE on Google Cloud with Cluster API Provider GCP

A development and evaluation setup: NVKE on one Compute Engine VM, with the upstream Cluster API Provider GCP (CAPG) installed to create the machines of workload clusters. Google Cloud is not one of NVKE's infrastructure providers; [Infrastructure providers](../../docs/operate/infrastructure-providers.md) lists the supported set. The setup uses the `infra` value of `supportedInfraProviders`, with which a cluster request carries its own Cluster API manifests.

Follow the guides in order:

1. [Prepare a Google Cloud project and VM for NVKE](prepare.md): the network, the VM, the build and bootstrap tools, and NVKE built from source on the VM.
2. [Install NVKE on Google Cloud with Cluster API Provider GCP](capg-install.md): the VM as a node, a one-node management cluster, and the management plane with CAPG.
3. [Create a workload cluster on Google Cloud with Cilium](tenant-create-cilium.md): a cluster request with `cniPlugin: none`, the first-boot script that turns a stock VM into a node, and the Cilium install that makes the nodes `Ready`.

The first two guides end with an NVKE API that accepts cluster requests. The third creates one workload cluster through it and deletes it again.

The second guide runs each of these files at the step that needs it. Each solves one problem that is specific to Google Cloud, and none automates the setup.

| File | What it does |
|---|---|
| `short-hostname.sh` | Gives the VM a short static hostname that survives a reboot |
| `ovs-bridge.sh` | Moves the VM's network interface onto an Open vSwitch bridge with the interface's MAC address, and puts the original netplan files back if the bridge does not come up. `status` and `rollback` are its other subcommands |
| `controller-capg-rbac.yaml` | Grants the NVKE controller's service account rights on CAPG's kinds |
