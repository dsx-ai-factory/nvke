# CA rotation

This page describes how to rotate a workload cluster's certificate authorities (CAs) in an emergency and on a plan.

## Emergency rotation

> **Warning:** Step 1 takes the cluster down on purpose, with no drain and no graceful shutdown.

### Step 1: contain the nodes

Stop the kubelet, `kube-apiserver` and etcd on the nodes of a managed cluster, control plane and workers:

WIP

For control-plane nodes the NVKE controller cannot reach, and for worker nodes NVKE does not manage, run the script from `agent/scripts`:

```bash
./nvke-contain-remote.sh ssh --login <LOGIN> <NODE> [<NODE> ...]
```

`<LOGIN>` is an SSH user with passwordless `sudo`. Each `<NODE>` is a hostname or IP address. The script runs `nvke-contain-node.sh`, from the same directory, on every node at the same time.

When every node is contained, it exits with status 0:

```text
cp-1       contained
cp-2       contained
worker-1   contained
all 3 node(s) contained
```

Otherwise it exits with status 1 and names each node that is not contained:

```text
cp-3       UNREACHABLE (exit 255)
    ssh: connect to host cp-3 port 22: No route to host
worker-2   NOT CONTAINED
    kubelet	FAILED	unit is 'enabled' and 'failed', want masked and not running
    kube-apiserver	verified
    etcd	verified
2 of 3 node(s) are NOT confirmed contained
```

`UNREACHABLE` means the script could not run on that node, which may still be serving. `NOT CONTAINED` means it ran and a step failed, as the kubelet did here.

### Step 2 and later

TBD

## Planned rotation

TBD
