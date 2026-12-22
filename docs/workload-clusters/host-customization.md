# Control-plane host customization

This page describes how to write files and run commands on each control-plane node of a workload cluster, with `controlPlaneConfig.hostCustomization.preBootstrap`. Use it for custom host configuration that runs after cloud-init and before kubeadm. You set this property on cluster creation or patch it for existing clusters, where it applies only to new nodes. Worker nodes never receive it.

## Before you begin

- Refer to [Create a workload cluster](create.md).
- The node agent in your control-plane node image supports host customization. NVIDIA Kubernetes Engine (NVKE) refuses to provision a node whose agent does not support it.
- Ensure your files and commands hold no secrets and that no command outputs a secret. NVKE does not redact file content, commands, or command output, and the output of a failed command appears in the node's provisioning message.

## What happens on each node

NVKE sends your files and commands to the node agent in the same request that starts kubeadm. The agent:

1. Writes each file in the request atomically, first the files NVKE manages and then the files from `hostCustomization`.
2. Runs your commands in order, each as root.
3. Runs `kubeadm init` or `kubeadm join`.

The first file or command that fails stops the node's bootstrap, and kubeadm does not start. Host customization uses the same timeouts and retries as `kubeadm init` and `kubeadm join`, so a command has no time limit of its own. If a command needs one, enforce it in the command. Your files and commands run again each time NVKE retries a node's bootstrap, so write commands to be idempotent and safe to run concurrently.

## Create a cluster with host customization

1. Add `hostCustomization` under `controlPlaneConfig` in your create spec.

   ```yaml
   controlPlaneConfig:
     desiredCount: 3
     hostCustomization:
       preBootstrap:
         files:
           - path: /etc/sysctl.d/99-example.conf
             content: |
               net.core.somaxconn = 4096
             owner: root:root
             permissions: "0644"
         commands:
           - sysctl --system
   ```

   Each file takes these required fields:

   | Field | Value |
   |---|---|
   | `path` | An absolute path, up to 512 characters, distinct from the other files. A path NVKE writes itself is rejected: the SPIRE agent files, the files NVKE sends in the kubeadm request, the etcd encryption config, and the kube-vip manifest and config while NVKE configures kube-vip for the cluster. |
   | `content` | The file's contents, up to 10,240 characters. |
   | `owner` | `user:group`, such as `root:root`. |
   | `permissions` | Octal permission bits, such as `0644`. |

   `preBootstrap` takes up to 32 files and 32 commands. A command is 1 to 4,096 characters and is not blank.

2. Create the cluster.

   ```bash
   nvkectl create cluster -f cluster.yaml
   ```

## Update a cluster with host customization

Send a patch, which replaces the current value in full, so files and commands are not merged.

1. Put the new value in a patch file, `host-customization.yaml`, under `controlPlaneConfig`.

   ```yaml
   controlPlaneConfig:
     hostCustomization:
       preBootstrap:
         files:
           - path: /etc/sysctl.d/99-example.conf
             content: |
               net.core.somaxconn = 8192
             owner: root:root
             permissions: "0644"
         commands:
           - sysctl --system
   ```

2. Send the patch.

   ```bash
   nvkectl patch cluster <WORKLOAD_CLUSTER> --patch-file host-customization.yaml
   ```

| The patch | Result |
|---|---|
| Leaves out `hostCustomization` | The current value is kept. |
| Sets `hostCustomization` | The new value replaces the current one. |
| Sets `hostCustomization: {}` | The customization is cleared. |

A change reaches control-plane nodes created after it. A node uses the control-plane config it was created with, so a change does not reach the retries of a node that is already failing.

## Verify

Verify on a control-plane node created after the change, because existing nodes do not run a patched customization.

1. Check the cluster's status.

   ```bash
   nvkectl get clusters <WORKLOAD_CLUSTER>
   ```

   The `STATUS` column reads `Provisioned`. A file or command that fails stops the node's bootstrap, so a node created after the change has written all of its files and run all of its commands.

2. Check the result of a file or command on a control-plane node created after the change, such as the contents of a file you wrote.

   ```bash
   ssh <NODE_ADDRESS> cat /etc/sysctl.d/99-example.conf
   ```

   `<NODE_ADDRESS>` is the address of a control-plane node, and the output matches the `content` you set. A node that fails to provision shows the output of the failing command in its provisioning message.

## Example: kube-vip and FRR with an external load balancer

With `loadBalancer.external`, NVKE uses the address you give as the API endpoint but does not manage kube-vip, so you must make sure traffic sent to that address reaches the control-plane nodes. This example does that with kube-vip and Free Range Routing (FRR) static pods that host customization writes on each node. FRR is the BGP speaker that announces the address.

The files hold `@NAME@` placeholders for values that differ per node. Files are written before commands run, so a command can fill them in. The complete example's command fills every placeholder.

```yaml
# Graceful termination: when NVKE deletes a control-plane node, its node agent
#   1. reads the VIP from /etc/kubernetes/manifests/kube-vip.yaml,
#   2. moves that file out so the kubelet stops kube-vip, which stops announcing the VIP,
#   3. closes the established connections to the VIP and removes the VIP from lo,
#   4. checks that no new connections to the VIP arrive, then
#   5. stops kube-apiserver.
# For a custom kube-vip to get this behavior:
#   - Write its manifest to /etc/kubernetes/manifests/kube-vip.yaml. The agent finds it by that name.
#   - Give it a container named kube-vip with the env var address set to the VIP as a literal IPv4
#     value. If you set vip_interface it must be lo, and if you set vip_cidr it must be "32".
#     A file that exists but doesn't meet this makes the node delete fail.
# The FRR static pod is not stopped. Terminating kube-vip closes its BGP TCP connection to FRR,
# and FRR then withdraws the VIP route.
controlPlaneConfig:
  desiredCount: 3
  loadBalancer:
    external:
      host: 172.31.1.250
  hostCustomization:
    preBootstrap:
      files:
        - path: /etc/kubernetes/manifests/kube-vip.yaml
          owner: root:root
          permissions: "0644"
          content: |
            # kube-vip static pod: adds the address to lo and announces it to the local FRR
            # Placeholders: @KUBE_VIP_IMAGE@, @FRR_IMAGE@, @VIP@, @NODE_IP@,
            #   @FRR_LOCAL_ADDRESS@, @FRR_LOCAL_ASN@, @KUBE_VIP_LOCAL_ADDRESS@,
            #   @KUBE_VIP_LOCAL_ASN@
        - path: /etc/kubernetes/manifests/frr.yaml
          owner: root:root
          permissions: "0644"
          content: |
            # FRR static pod: announces the address to the router or gateway,
            # with its config mounted from /etc/kubernetes/frr
            # Placeholders: @FRR_IMAGE@
        - path: /etc/kubernetes/frr/frr.conf
          owner: root:root
          permissions: "0644"
          content: |
            # FRR config: peers with the router or gateway and with the local kube-vip
            # Placeholders: @FRR_LOCAL_ASN@, @NODE_IP@, @FRR_PEER_ADDRESS@,
            #   @FRR_PEER_ASN@, @KUBE_VIP_LOCAL_ADDRESS@, @METALLB_LOCAL_ADDRESS@
      commands:
        - |
          NODE_IP=$(ip -4 route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p' | head -1)
          FRR_PEER_ADDRESS=$(ip -4 route show default | sed -n 's/^default via \([0-9.]*\).*/\1/p' | head -1)
          sed -i -e "s|@NODE_IP@|$NODE_IP|g" -e "s|@FRR_PEER_ADDRESS@|$FRR_PEER_ADDRESS|g" \
            /etc/kubernetes/manifests/kube-vip.yaml /etc/kubernetes/frr/frr.conf
```

The complete example, `cli/examples/capd-external-lb-cluster.yaml`, runs on a local Cluster API Provider Docker (CAPD) cluster. `controller/hack/create-capd-external-lb-cluster.sh` creates that cluster. The address in `loadBalancer.external.host` must equal the `VIP` that the example's command sets.

## Next steps

- [Create a workload cluster](create.md) for the other cluster settings, including the ones you can patch after creation.
