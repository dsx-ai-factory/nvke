# Pod VM Cluster API infrastructure provider

This provider makes one pod for each Cluster API machine. The pod runs in a
virtual machine through a Kata RuntimeClass of the host cluster, so the node
has its own kernel. Each pod has two block volumes and one fixed address on the
node network.

Use it to run the control plane nodes of a cluster as pods of the cluster that
runs Cluster API. A new machine needs no spare host: the provider makes the pod,
the volumes and the address on demand, and it deletes them with the machine.

The [decision record](../docs/adrs/20261127-control-plane-nodes-as-kata-pods.md)
of this design has the decision, its consequences and the options that were
considered.

## Status

This provider is an experiment. It is not a supported way to host a control
plane.

It is proven with one kind of host cluster: a kind cluster on one machine,
which [controller/hack/podvm-kind](../controller/hack/podvm-kind/README.md)
brings up. The flows of that page ran on amd64 and on arm64. One CI lane,
[`PodVM E2E`](../.github/workflows/podvm-e2e.yml), runs them on amd64, on one
runner. The lane is advisory, so no merge waits for it. No test ran on a
site.

[What is not covered](#what-is-not-covered) has what no run shows.
[What a supported preview needs](#what-a-supported-preview-needs) has the
open work.

## Layout

| Path | Content |
|---|---|
| `api/v1alpha1/` | The three kinds, their deepcopy functions, and the provider ID format |
| `controllers/` | The cluster and machine reconcilers |
| `cmd/manager/` | The standalone controller-manager binary |
| `config/` | CRDs, RBAC, and the controller Deployment |
| `config/samples/` | Sample objects and a sample cluster request, with example values |
| `Dockerfile` | The standalone provider image |
| `node-image/` | The node image that the pods run, and the guest kernel options that it needs |

The provider imports nothing from the NVKE controller. It reads only the
Kubernetes API, Cluster API, and its own types. It has its own Go module, binary,
image, and deployment.

## Kinds

| Kind | Scope | Purpose |
|---|---|---|
| `PodVMCluster` | Namespaced | Says where and how the pods of one cluster run, and holds its address range |
| `PodVMMachine` | Namespaced | One machine: one pod, two volume claims, one address |
| `PodVMMachineTemplate` | Namespaced | The template that Cluster API renders into a machine |

A `PodVMCluster`:

```yaml
spec:
  podNamespace: example-pods        # must exist, the provider does not make it
  runtimeClassName: kata-podvm      # a Kata runtime with a node kernel
  networkAttachment:
    name: nodenet                   # NetworkAttachmentDefinition of the node network
  addressRange:
    cidr: 172.28.1.0/24             # the block that the provider gives out
    prefixLength: 16                # the prefix length of the node network
  failureDomainLabelKey: topology.kubernetes.io/zone
  controlPlaneService:              # optional: the provider makes the Service
    annotations:                    # of the control plane endpoint
      metallb.io/loadBalancerIPs: 203.0.113.10
```

The annotation asks the load balancer for a fixed address. This one is the
annotation of MetalLB. Another load balancer has its own.

A `PodVMMachineTemplate`:

```yaml
spec:
  template:
    spec:
      image: registry.example.com/nvke/podvm-node:1.36.4
      resources:
        cpu: "4"
        memory: 8Gi
      volumes:
        var:
          storageClassName: block-storage
          size: 40Gi
        etcd:
          storageClassName: block-storage
          size: 10Gi
```

## What the cluster controller does

It checks the spec and reports `status.initialization.provisioned`. The core
Cluster API machine controller waits for that field.

```
1. spec.addressRange is an IPv4 block inside the node network, with at least
   one usable address.
2. The namespace of spec.podNamespace exists.
3. The block does not overlap the block of an older PodVMCluster. The older
   cluster keeps its range, so a new cluster cannot take addresses from it.
4. Publish status.failureDomains from the nodes of the host cluster.
5. With spec.controlPlaneService: make the Service of the control plane
   endpoint, and wait until the load balancer gave it an address.
```

The provider does not use the first and the last address of the block, and it
does not use the network address and the broadcast address of the node network.
The block `172.28.1.0/24` gives the addresses `172.28.1.1` to `172.28.1.254`.

A failure domain is one value of the node label `spec.failureDomainLabelKey`.
When no node carries that label, each host node is one failure domain, from the
label `kubernetes.io/hostname`. A node that is unschedulable, or that has a
taint with the effect `NoSchedule` or `NoExecute`, is in no failure domain. Each
domain has `controlPlane: true`.

A cluster with no control plane Service has no finalizer, and its delete never
waits for the provider.

### Fields that cannot change

The provider makes the pod of a machine again after a lost pod and after a
reboot request, from the `PodVMCluster` as it is at that time. So a changed
field would reach the machines that exist one at a time, in no order, each on
the volumes of its old pod. The API server refuses a change of these fields:

| Field | What a change would do |
|---|---|
| `podNamespace` | New machines would run in another namespace than the machines that exist and the control plane Service |
| `addressRange` | The machines that exist hold addresses of the old block |
| `controlPlaneService` | See [The control plane Service](#the-control-plane-service) |
| `runtimeClassName` | The next pod of each machine would run in another runtime. What the RuntimeClass names can change in the host cluster, for example with a new version of Kata |
| `networkAttachment` | The next pod of each machine would be on another network than the pods that still run, with an address of the same block |
| `failureDomainLabelKey` | The cluster would report other failure domains than the ones that the machines that exist name. The next pod of a machine that was placed by a value of the old label would find no host node |

These are all fields of the spec: a `PodVMCluster` does not change after it
exists. The labels of the host nodes can change, and the cluster then reports
the failure domains of the new values. A machine that exists keeps the failure
domain that it names, so a host node must keep a value that such a machine
names.

### The control plane Service

With `spec.controlPlaneService` the cluster controller makes the shared endpoint
of the API servers: one Service of the type `LoadBalancer` in the pod namespace.

| Point | Value |
|---|---|
| Name | `<cluster-name>-control-plane`, from the name of the owner Cluster |
| Selector | `cluster.x-k8s.io/cluster-name: <cluster-name>`, `cluster.x-k8s.io/control-plane: ""` and `podvm.infrastructure.cluster.x-k8s.io/owner-namespace: <namespace>`, with the namespace of the `PodVMCluster`. A control plane pod of the cluster has these three labels |
| Port | 6443, to port 6443 of the pod |
| From the spec | `annotations`, `loadBalancerClass` and `externalTrafficPolicy` |

The name of a Cluster is unique only in its namespace, and clusters of more
than one namespace can share a pod namespace. So the selector has the
namespace of the `PodVMCluster` too. The name alone would also select the
control plane pods of a cluster with the same name in another namespace.

The NVKE controller takes the endpoint from its own cluster request, so the
address of the Service must be known before the request. Ask the load balancer
for a fixed address in `annotations`, and give the same address to the NVKE
controller as `controlPlaneEndpoint.external.host`.

So the address is set in two places, in the request to NVKE and in the
Service of the provider, and the caller keeps the two equal. The provider
does not compare them. The port in the request is 6443, the port of the
Service.

The cluster is not provisioned before the Service has an address, because the
first node of the cluster needs the endpoint. Until then the `Ready` condition
is false with one of these reasons:

| Reason | Meaning |
|---|---|
| `WaitingForOwnerCluster` | Cluster API has not set the owner reference yet. The Service selects the name of the owner Cluster |
| `ControlPlaneServiceNameInvalid` | The name of the Cluster gives no valid Service name. It must start with a letter, have no dot, and have at most 49 characters |
| `ControlPlaneServiceConflict` | A Service with that name exists and belongs to something else. The provider does not change it and does not delete it |
| `WaitingForLoadBalancerAddress` | The Service exists, and the load balancer gave it no address yet |

Two clusters with the same name that both ask for a control plane Service
cannot share a pod namespace, because both need the same Service name. The
cluster that makes the Service first keeps it. The other one waits with
`ControlPlaneServiceConflict` and is not provisioned, and it makes its own
Service when the first one is gone.

`spec.controlPlaneService` cannot be added, removed or changed after the
`PodVMCluster` exists. The provider makes a Service that is gone again. In a
Service that exists, it sets the selector back to these three labels when the
selector differs, and it changes nothing else.

A finalizer holds a `PodVMCluster` with a control plane Service until that
Service is gone. The provider deletes only the Service that carries its owner
labels with the UID of the cluster.

With no `spec.controlPlaneService` the provider makes no Service, and the caller
brings the endpoint. A Service of the caller for the control plane pods needs
the same three labels in its selector.

## What the machine controller does

```
1. Wait for the owner Machine and for its spec.bootstrap.dataSecretName.
2. Take the lowest free address of the range. The set of used addresses is
   status.address of every PodVMMachine, read from the API server at that
   moment. There is no allocation table.
3. Write status.address, status.hardwareAddress, status.podNamespace and
   status.podName. This happens before any object exists.
4. Copy the bootstrap Secret into the pod namespace, one time.
5. Make the two volume claims. Write their UIDs to status.volumeClaims, one
   time. Then make the pod.
6. When the pod has a node, write status.failureDomain, one time.
7. When the node agent in the pod answers, write status.addresses, then
   spec.providerID, then status.initialization.provisioned.
8. Set spec.providerID on the Node of the new cluster.
```

### When a machine is ready

A machine is ready when the node agent in its pod answers. The pod has a startup
probe that opens a TCP connection to port 15005, the secure port of
`nvke-agent`, each 2 seconds. When the connection works, the kubelet marks the
container `node` as started. The provider then writes `status.addresses`, the
provider ID and the provisioned flag, in that order.

The reason is the next step of the NVKE controller. It waits for an address,
stores it one time, and calls the node agent at that address a moment later. A
failed call costs it a long retry wait. So the provider does not report the
address at the allocation, when no pod exists. `status.address` holds the
address from the allocation on, for the uniqueness rule and for an operator.

The probe gives a node 20 minutes to come up. After that the kubelet starts the
container again, with the same volumes.

Until then the `Ready` condition is false. The reason is `WaitingForPod` while
the pod does not run, and `WaitingForNodeAgent` while the pod runs and the agent
does not answer. A pod that the scheduler cannot place has a reason of its own,
see [A pod with no place](#a-pod-with-no-place).

A create call that the API server of the host cluster rejects has the reason
`CreateRejected`, and the message is the answer of the API server. Examples are
a RuntimeClass that does not exist, a pod security rule of the pod namespace
and a quota. The controller tries again after 30 seconds.

The controller reconciles one machine at a time, and the Deployment runs with
leader election. Both are needed: step 2 is safe only when one writer gives out
addresses.

The machine controller keeps a cache of the pods that carry its owner labels
only. It reads Secrets and volume claims directly from the API server and keeps
no cache of them.

### The pod

This is the contract with the node image. The image side is in
[node-image/](node-image/README.md).

| Point | Value |
|---|---|
| Name and hostname | The name of the owner Machine. A new pod for the same machine has the same name |
| Namespace | `spec.podNamespace` of the `PodVMCluster` |
| Container | One container named `node`, privileged, with the image of the machine. No command and no arguments |
| Runtime class | `spec.runtimeClassName` of the `PodVMCluster` |
| Resources | The CPU and the memory of the machine, as limits and as requests |
| Volume devices | `/dev/podvm-var` and `/dev/podvm-etcd`, from the claims `<name>-var` and `<name>-etcd` with the volume mode `Block` |
| Bootstrap data | The Secret `<name>-bootstrap`, mounted read only at `/etc/podvm/bootstrap`, with the file `value` |
| Environment | `PODVM_MACHINE_NAME`, `PODVM_NODE_ADDRESS` (the address with the prefix length), `PODVM_NODE_INTERFACE` (`net1`) |
| Network annotation | `k8s.v1.cni.cncf.io/networks` with one entry: the name and the namespace of the network attachment, `ips` with the address, `mac` with the hardware address |
| Hardware address | `02:00` and the four bytes of the address. `172.28.1.21` gives `02:00:ac:1c:01:15` |
| Labels | `cluster.x-k8s.io/cluster-name`, `cluster.x-k8s.io/control-plane` when the Machine has it, `podvm.infrastructure.cluster.x-k8s.io/machine-name`, and three labels that name the owner `PodVMMachine` |
| Startup probe | For each machine: a TCP connection to port 15005 (`nvke-agent`), each 2 seconds, for at most 20 minutes |
| Readiness probe | For a control plane machine: the program `/usr/local/bin/podvm-endpoint-ready` of the node image, run in the container `node`, each 2 seconds, with 3 seconds for an answer. The pod is out after 3 failures in a row |
| Grace period | 20 seconds for a pod that is deleted |
| Provider ID | `podvm://<pod-namespace>/<pod-name>` |

The pod has no token of the host cluster and no service links.

The control plane Service selects the first two labels and the label with the
namespace of the owner, so it is one shared endpoint for the API servers of
one cluster. Only a pod with a ready API server is behind it.
The provider makes that Service when the `PodVMCluster` asks for it, see
[The control plane Service](#the-control-plane-service).

The readiness probe is the health check of that Service. It runs the program
`podvm-endpoint-ready` in the guest, and the node image must have it. The
program passes when both of these are true:

- The file of the control plane endpoint gate of the node does not exist.
- `/readyz` of the local API server answers within 2 seconds with a status
  code below 400.

The node agent writes the gate file before an operation that restarts the API
server, and removes it after the operation. So the Service stops new connections
to a node while its API server still answers. A call from the kubelet to port
6443 cannot see the gate, which is why the probe runs a program and makes no
HTTPS call. The provider does not know the path of the gate file: the node image
sets it for the program and for the node agent. The gate needs a node agent
that has it, see [What the NVKE controller needs](#what-the-nvke-controller-needs).

The readiness probe takes a pod out of that Service after about 6 seconds of
failed answers, and after about 9 seconds when each probe runs into its time
limit. One slow answer does not take a pod out.

A deleted pod gets 20 seconds to stop. A control plane node does not stop by
itself in the default of 30 seconds, so a longer time only delays the new pod
after a reboot request, and the end of a delete.

### Isolation

The container `node` is privileged, because a node runs systemd, the kubelet
and a container runtime. With a Kata runtime the privilege stays in the guest.
The pod has nothing of the host node:

- No host network. The pod has a network namespace of its own.
- No `hostPath` volume. The volumes of the pod are the two volume claims and
  the copy of the bootstrap Secret.
- No socket of the host node.
- No service account token of the host cluster.

One example is the node agent. It runs `swapoff -a` when it starts. In a pod
that shares the kernel of the host node, that call reaches the host node. In
a Kata pod it reaches only the guest.

The host cluster must give one setting for this. The runtime handler of the
RuntimeClass must have `privileged_without_host_devices = true` in the
configuration of the container runtime. Without the setting a privileged
container gets the devices of the host node. The installer of Kata Containers
4.4.0 writes the setting for each of its handlers, for containerd and for
CRI-O. A handler that an operator makes by hand needs the setting too.

### Placement

`Machine.spec.failureDomain` becomes a required node rule of the pod: the node
has that value in the label `spec.failureDomainLabelKey`, or it is the host node
with that name. The pods of one cluster prefer different host nodes. That rule
is a preference, so the extra pod of a rollout can start.

Kubernetes does not let the node rule of a pod change. So the rule is also the
record of the failure domain that a pod was built for. The provider reads it
from the pod and keeps no annotation for it, so a pod of an earlier version of
the provider needs nothing.

A machine that has a place keeps it. When the pod of a machine first has a
node, the provider writes the failure domain of the node rule of that pod to
`status.failureDomain` of the `PodVMMachine`. It writes the field one time and
never changes it. Each later pod of the machine, after a lost pod or a reboot
request, gets the node rule of that failure domain, also when the Machine
names another one by then. The volumes of the machine can be on a host node of
the first failure domain, and a pod with another rule could never start there.
A machine whose pod has no node rule gets no record.

`status.failureDomain` is the field of the Cluster API contract for an
infrastructure machine. Cluster API copies it to `status.failureDomain` of the
Machine when the machine is provisioned, and does nothing else with it. So the
status of the Machine says where the node runs, also when
`Machine.spec.failureDomain` names another failure domain.

A caller can move a Machine to another failure domain in place: it changes
`Machine.spec.failureDomain` and deletes nothing. The provider acts when the
failure domain of a Machine changes for a machine that is not provisioned. What
it does depends on the pod and on the machine:

| The pod | What the provider does |
|---|---|
| Has no node. The machine has no record in `status.failureDomain`, is not provisioned, and none of its volume claims is bound | It deletes the pod and makes it again with the node rule of the new failure domain. The new pod has the same name, the same address, the same hardware address and the same two volume claims |
| Has no node, and a volume claim of the machine is bound | Nothing. A bound claim ties the node to the place of its volume. The pod keeps its node rule, and the message of the `Ready` condition says that the claim is bound and that the pod does not follow the Machine |
| Has no node, and the machine has a record in `status.failureDomain` or is provisioned | Nothing. The pod keeps its node rule. For a machine with a record it is the rule of the record |
| Has a node | Nothing. The pod stays where it is, also when it does not run yet |

The same holds when a Machine gets its first failure domain and when it loses
its failure domain: a pod of the first row is made again with the rule, or
with no rule.

The provider does not change the Machine. For a pod that stays, the Machine
names a failure domain in which its node does not run.

With binding at the first use the claims of a pod that never had a node are
not bound, so the first row is the usual case, see
[The block volumes](#the-block-volumes). A claim is bound while the pod has no
node with immediate binding, and after an earlier pod of the machine had a
node.

One window is known and is not closed. The scheduler binds the volume claims
of a pod just before it gives the pod its node. When the provider deletes the
waiting pod in that moment, the claims are bound in the first failure domain,
and the new pod has the node rule of the second. The new pod then cannot
start, and the provider leaves it as it is, by the second row of the table.
The way out is a new Machine. Delete the node, so that the NVKE controller
makes a new node with new claims. The window is from the code, not tested.

### A pod with no place

The scheduler of the host cluster can find no node for a pod, for example when
the host node of the failure domain has no free volume or not enough memory. It
then writes the pod condition `PodScheduled` with the status `False` and the
reason `Unschedulable`. The pod stays pending, and the scheduler tries again
when the host cluster changes.

The provider reports that state in the `Ready` condition of the `PodVMMachine`,
with the status `False`:

| The pod | Reason | Message |
|---|---|---|
| Has the node rule of a failure domain | `FailureDomainUnavailable` | `failure domain "<failure domain>": Pod <namespace>/<name> cannot be scheduled: <text of the scheduler>` |
| Has no node rule | `PodUnschedulable` | `Pod <namespace>/<name> cannot be scheduled: <text of the scheduler>` |

The start `failure domain "<failure domain>":` of the first message is a
contract with the caller: a caller that moves a Machine to another failure
domain matches it with the failure domain that the Machine names, in the same
form for each provider.

The failure domain in the message is the one of the node rule of the pod. So
a report never names a failure domain in which the scheduler did not try the
pod. The Machine can name another failure domain at that time: for a moment
after a caller moved the Machine, and for a pod that stays, see
[Placement](#placement). The caller then finds no report about the failure
domain that the Machine names, and it does not move the Machine again.

The provider does not look at the cause. Each pod that the scheduler cannot
place gets `FailureDomainUnavailable` when the pod has the node rule of a
failure domain, also when no host node at all can take the pod. A caller that
answers the reason with another failure domain then tries each one for
nothing. This is from the code, not tested.

The provider does not pick another failure domain. While the Machine names the
failure domain of the pod, the provider leaves the pod to the scheduler. When
the pod gets a node, the reason goes back to `WaitingForPod`, and the machine
comes up the usual way. When the Machine names another failure domain and the
machine has no place yet, the provider deletes the pod and makes it again for
that failure domain, see [Placement](#placement). The reason is then
`WaitingForPod` until the scheduler has looked at the new pod. Another reason
of `PodScheduled`, for example `SchedulerError`, is not reported this way.

`FailureDomainUnavailable` is a contract with the NVKE controller. Cluster API
copies the `Ready` condition of the `PodVMMachine` into the
`InfrastructureReady` condition of the Machine, with the same status, reason
and message. The NVKE controller reads the reason there. The provider sets
this reason for no other state.

What follows the report is the rule of the NVKE controller, and each time in
it is a time of the NVKE controller. The provider reports, and it has no
timer for this state. An NVKE controller with the move of a pending control
plane node has this rule. When the node keeps the report for a grace period,
10 minutes by default, and the cluster has another control plane failure
domain, the NVKE controller changes `spec.failureDomain` of the Machine to
that failure domain. It deletes nothing. It marks the failure domain that the
node left, for 3 hours, and in that time a new node of the cluster starts in
a failure domain with no mark. A node that still waits after a move is moved
again after the next grace period. A move takes a failure domain with a mark,
or one that the node left before, when no other is left. With one failure
domain the node stays where it is. The grace period is the chart value
`controlPlaneFailureDomainFallback.gracePeriod` of the NVKE controller. In a
tree with the move, the section "When a failure domain has no room" of
[Infrastructure Providers](../docs/operate/infrastructure-providers.md) has
the rule. It needs an NVKE controller with the move, see
[What the NVKE controller needs](#what-the-nvke-controller-needs).

The provider follows the move, by the first row of the table in
[Placement](#placement). The machine keeps its address and its claims, and
only the pod is made again. Right after a move the condition can still hold
the report about the failure domain that the node just left. The start of the
message is there for this case: the NVKE controller counts a report only when
it names the failure domain of the Machine.

The move ran in four cluster tests, on amd64 and on arm64, each a rollout on
a host cluster with three failure domains, one of them full. One to three new
nodes of a rollout waited, and the NVKE controller moved each of them one
time, about 10 minutes after the report. How many wait depends on where the
control plane nodes run at the start. In one run the provider deleted the
waiting pod and made it again in the same second, and the new pod was ready,
with its node agent, 22 s to 44 s later. Each node joined, and each rollout
ended. In a run with three waits the third move went to a failure domain with
a mark, because no other was left. These are from the code and from unit
tests of the NVKE controller, and no run shows them: a second and a third
move of one node, and the moves of a node when no failure domain has room.

After a move the node can run on a host node that already has a control plane
node of the cluster, because the spread rule of the pods is a preference.

A mark changes the rollouts that follow. For 3 hours a rollout and a replace
start their new nodes in the other failure domains, and a new node waits for
one grace period when none of them has room. So in a test, fill a failure
domain after each other rollout of the test and not before one.

### A lost pod and a reboot

When the pod of a machine is gone, the provider makes it again with the same
name, the same claims, the same address and the same hardware address. For a
machine that has a place, the new pod also has the node rule of the failure
domain in `status.failureDomain`, see [Placement](#placement). The node
keeps its state on the two volumes. The provider does not copy the bootstrap
Secret again when the copy exists. A pod in the phase `Failed` or `Succeeded`
counts as lost: the provider deletes it and makes it again.

The new pod needs both volume claims of the machine as they were. When one of
them is lost, the provider makes no pod, see
[A lost volume claim](#a-lost-volume-claim).

While the new pod starts, `status.addresses`, the provider ID and the
provisioned flag stay as they are. The NVKE controller already knows the node
by them, and a removed address would look like a lost machine. Only the `Ready`
condition says that the node is not there yet.

The NVKE controller asks for a hard reboot with the annotation
`nvke.nvidia.com/reboot` on the Machine. The provider answers each new value of
the annotation one time: it deletes the pod, and the rule above makes the pod
again. It records the value in `status.lastRebootRequest`. The new virtual
machine has a new boot ID, which is the signal that the NVKE controller waits
for. The provider does not remove the annotation and does not write the
annotation `nvke.nvidia.com/reboot-complete-timestamp`: the NVKE controller
removes its request when it sees the new boot ID.

The NVKE controller writes that annotation for a worker only. A reboot label
on a control plane node is refused: the controller removes the label and asks
for nothing. So a control plane node of this provider gets no reboot request
from the NVKE controller, and the answer above is for a worker Machine of the
provider.

### A lost volume claim

The two volume claims hold the state of the node: `/var` with the identity of
the node, and the data of its etcd member. A node that starts on an empty
volume, with the name and the address of the machine, is not the node from
before. For etcd it is a member that comes back with no data. So the provider
makes no empty claim for a machine whose claims can hold state.

The provider keeps a record for this. After it made the two claims of a new
machine, and before it makes the first pod, it writes the UIDs of the claims
to `status.volumeClaims`. A guest can write to a claim only from the start of
a pod that mounts it, so the claims of a machine with no record are empty. A
claim that is gone before the record exists is made again.

Each time the provider must make a pod for a machine with the record, it reads
the two claims first. A claim is lost when one of these is true:

- The claim is gone.
- The claim has another UID than the record has. Another object took the
  name, with or without the owner labels of the machine.
- The claim is being deleted.
- The claim is in the phase `Lost`: its volume is gone.

The provider then makes no claim and no pod. The `Ready` condition of the
`PodVMMachine` is false with the reason `VolumeClaimLost`, and the message
names each lost claim:

```
PersistentVolumeClaim <pod-namespace>/<name>-etcd is gone. The volume claims of a machine hold the state of its node, so the provider makes no empty claim and no pod. Replace the node
```

Cluster API copies the reason and the message to the `InfrastructureReady`
condition of the Machine. `status.addresses`, the provider ID and the
provisioned flag stay, as for a lost pod. The provider looks again each 30
seconds, and the state does not clear by itself.

The way out is a new machine: replace the node, see
[A node that lost a volume claim](#a-node-that-lost-a-volume-claim). The
delete of the machine completes, because the provider takes an object that is
gone as deleted. A cluster with one control plane node cannot replace that
node, so there the loss of a volume claim is the loss of the cluster.

A provisioned machine with no record was made before the provider kept the
record. Its provisioned flag counts as the record, so a claim of it that is
gone is lost too. Its claims are known by their owner labels. It gets the
record when its pod and both of its claims exist.

### Delete

On the delete of a `PodVMMachine`, in each state of the machine, the provider
deletes the pod, the two volume claims and the copy of the bootstrap Secret.
It waits until all of them are gone and then removes its finalizer. The address
is free when the `PodVMMachine` is gone, so no new machine gets the address
while the old pod still runs.

The provider deletes only objects that carry its owner labels with the UID of
the machine. An object with the same name that belongs to something else stays.

A run can start from a cache that still shows a machine that is gone, most often
right after the finalizer was removed. Its write then gets "not found". The
provider asks the API server for the machine, and when the machine does not
exist the run ends with one line at the info level and no error. A "not found"
answer for a machine that exists is still an error.

## How the Node gets its provider ID

After the node agent answers, the machine controller reads the standard CAPI
`<cluster-name>-kubeconfig` Secret from the cluster namespace. It uses that
kubeconfig to find the Node with the name of the Machine in the new cluster and
sets `Node.spec.providerID`.

The machine controller does not overwrite a different provider ID. It reports
that conflict in the `Ready` condition. It waits and tries again when the
kubeconfig Secret or the Node does not exist yet.

With `nvkeOIDCAuth` in the NVKE controller, that kubeconfig has no client
certificate. Its user is the SPIRE exec-auth plugin, so the manager needs the
plugin, the SPIFFE workload API, a SPIRE identity, and a role for that identity
in the new cluster. The image of the provider has none of them: they come with
the deployment, and [Pod VM](../docs/site-bootstrap/infrastructure-providers.md#pod-vm)
of the infrastructure providers page says how. Without them the manager has
no credentials for the new cluster, and no Node gets its provider ID.

An API server that does not answer is a wait too, not an error. This is the
state of a cluster before its first node is initialized and after the NVKE
controller reset its control plane nodes for a delete. The machine stays ready,
the message of the `Ready` condition says that the provider ID of the Node is
not checked, and the controller looks again after 30 seconds. An API server
that answers and rejects the call, for example for missing rights, is an error.

The controller does not look at the Node of a machine that is being deleted:
neither when the `PodVMMachine` has a delete time, nor when its owner Machine
has one.

The look ends when Cluster API has found the Node. Cluster API finds the Node
by the provider ID and then sets `status.nodeRef` of the Machine. From then on
the controller does not call the new cluster for that machine. Each look has a
limit of 5 seconds, because the controller reconciles one machine at a time.

## Reasons of the Ready condition

The `Ready` condition of a `PodVMCluster` has one of these reasons:

| Reason | Status | Meaning |
|---|---|---|
| `SpecValid` | True | The spec passed each check. With a control plane Service, the Service has an address |
| `PodNamespaceNotFound` | False | The namespace of `spec.podNamespace` does not exist. The provider does not make it |
| `AddressRangeInvalid` | False | `spec.addressRange` is not usable. The message names the problem |
| `AddressRangeOverlap` | False | `spec.addressRange` overlaps the range of an older `PodVMCluster`. The older cluster keeps its range |
| `WaitingForOwnerCluster` | False | See [The control plane Service](#the-control-plane-service) |
| `ControlPlaneServiceNameInvalid` | False | See [The control plane Service](#the-control-plane-service) |
| `ControlPlaneServiceConflict` | False | See [The control plane Service](#the-control-plane-service) |
| `WaitingForLoadBalancerAddress` | False | See [The control plane Service](#the-control-plane-service) |

The `Ready` condition of a `PodVMMachine` has one of these reasons:

| Reason | Status | Meaning |
|---|---|---|
| `WaitingForOwner` | False | Cluster API has not set the owner reference to the Machine yet |
| `WaitingForCluster` | False | The `PodVMCluster` of the machine does not exist yet |
| `WaitingForBootstrapData` | False | The owner Machine names no bootstrap data Secret yet |
| `BootstrapDataNotFound` | False | The bootstrap data Secret of the owner Machine does not exist or has no value, and the pod namespace holds no copy of it |
| `NoAddressAvailable` | False | Each address of the range of the cluster is in use |
| `ResourceConflict` | False | An object with the name that the provider needs exists in the pod namespace and belongs to something else. The provider does not change it and does not delete it |
| `CreateRejected` | False | The API server of the host cluster rejected the pod, a volume claim or the copy of the bootstrap Secret. See [When a machine is ready](#when-a-machine-is-ready) |
| `CRDOutdated` | False | The API server did not keep `status.volumeClaims`, because the `PodVMMachine` CRD of the host cluster is older than the provider. The provider makes no pod for such a machine. See [Render and apply the manifests](#render-and-apply-the-manifests) |
| `VolumeClaimLost` | False | A volume claim of a machine whose claims can hold state is gone, is being deleted, lost its volume, or is not the claim of the record. The provider makes no empty claim and no pod. See [A lost volume claim](#a-lost-volume-claim) |
| `WaitingForPod` | False | The pod is not made yet, the pod does not run yet, or the provider deletes the pod and a new pod follows |
| `FailureDomainUnavailable` | False | The scheduler cannot place the pod, and the pod has the node rule of a failure domain. See [A pod with no place](#a-pod-with-no-place) |
| `PodUnschedulable` | False | The scheduler cannot place the pod, and the pod has no node rule. See [A pod with no place](#a-pod-with-no-place) |
| `WaitingForNodeAgent` | False | The pod runs, and the node agent in it does not answer yet |
| `PodRunning` | True | The pod runs, and the node agent in it answers |
| `NodeProviderIDConflict` | False | The Node of the new cluster has a provider ID that is not the one of the machine. See [How the Node gets its provider ID](#how-the-node-gets-its-provider-id) |
| `Deleting` | False | The machine is being deleted, and the provider waits until the pod, the volume claims and the copy of the bootstrap Secret are gone |

A machine that needs an address shows `PodNamespaceNotFound`,
`AddressRangeInvalid` or `AddressRangeOverlap` too, when the spec of its
`PodVMCluster` does not pass that check.

## What the provider does not do

- It does not make the pod namespace, the RuntimeClass, the network attachment
  or a storage class. They are inputs.
- It does not choose the address of the control plane endpoint. The caller asks
  the load balancer for a fixed address and gives the same address to the NVKE
  controller.
- It does not move a pod after the loss of a host node. A volume of a lost node
  may not attach on another node, and nothing fences the old virtual machine.
  An operator starts the replace.
- It does not pick another failure domain for a pod that cannot be scheduled.
  The pod stays pending, and the machine stays not provisioned. The provider
  reports the state, and the NVKE controller decides. When the Machine then
  names another failure domain, the provider makes the pod again for it, see
  [Placement](#placement).
- It does not move a machine that has a place. When the Machine names another
  failure domain, a pod that has a node stays, and so does the pod of a
  machine with a record in `status.failureDomain`, with a bound volume claim,
  or with the provisioned flag.
- It does not check another user of the node network. The address range must
  belong to the provider alone.
- It does not support IPv6 addresses. The hardware address comes from an IPv4
  address.
- It does not change a pod in place. A new image, a new size or new volumes
  are a new machine. The API server enforces it: `spec.image`,
  `spec.resources` and `spec.volumes` of a `PodVMMachine` cannot change. A
  `PodVMMachineTemplate` can change, and the change reaches only machines that
  are made after it.
- It does not build the node image. The image must meet the pod contract above,
  as the image of `node-image/` does.

## Security and trust

### The pod and its runtime

The container of a pod is privileged, and the pod has no host network, no
`hostPath` volume and no service account token of the host cluster, see
[Isolation](#isolation). What the privilege reaches depends on the runtime
of the pod.

`spec.runtimeClassName` of a `PodVMCluster` is a name. The provider writes
it into each pod and checks nothing about it. It does not check that the
handler of the RuntimeClass is Kata, and it does not check the settings of
the handler. With a handler that shares the kernel of the host node, the
same pod is a privileged container on the host node. So the isolation of a
node is the isolation of the RuntimeClass that its `PodVMCluster` names.

### Who may create the objects

The provider has no admission check of its own. It takes the fields of its
objects as they are:

- A `PodVMCluster` names the pod namespace, the RuntimeClass and the network
  attachment.
- A `PodVMMachineTemplate` and a `PodVMMachine` name the image and the size.
- A RuntimeClass names the handler that a pod runs in.

So whoever can create one of these objects decides where a privileged pod
runs, what it runs, and in what. The operator of the host cluster must
restrict who may create a `PodVMCluster`, a `PodVMMachineTemplate`, a
`PodVMMachine` and a RuntimeClass. The NVKE controller makes the first two
from the cluster request of its caller, so a caller of that API sets their
fields.

### The node network

Each pod has a second interface on the node network, see
[The node network](#the-node-network). A NetworkPolicy of the host cluster
may not cover that interface: it depends on the network plugins of the host
cluster. The provider makes no policy for it. The nodes answer on that
network, among others the node agent on port 15005 and the API server on
port 6443. So the operator of the host cluster must say what guards the node
network: which pods can get an interface there, and what can reach the nodes
on it.

### The rights of the provider

The role of the provider is a ClusterRole, bound for the whole host cluster,
because `spec.podNamespace` can name each namespace. `config/rbac/role.yaml`
has it. In each namespace the provider can do this:

| Object | Rights | What the provider needs them for |
|---|---|---|
| Secrets | get, create, delete | It reads the bootstrap data Secret of a Machine and the kubeconfig Secret of the new cluster. It makes and deletes the copy of the bootstrap data in the pod namespace. It cannot list Secrets |
| Volume claims | get, create, delete | The two claims of each machine |
| Pods | get, list, watch, create, delete | The pod of each machine, which is privileged |
| Services | get, list, watch, create, patch, delete | The control plane Service. The patch right is for its selector |

The role does not hold the provider to its own objects. The code does: the
provider changes and deletes only an object that carries its owner labels.
With the role alone, the provider can read each Secret of the host cluster
whose name it knows, and it can make a privileged pod in each namespace.

### The identity of a node

A pod has no TPM, so a node gets its SPIRE identity from a join token. The
token is in the bootstrap data, and it works one time. The provider copies
the bootstrap data into the pod namespace, and the pod mounts the copy read
only. So whoever can read Secrets in the pod namespace, or in the namespace
of the Machine, can read the bootstrap data of a node.

The provider also calls the new cluster, to set the provider ID of a Node,
see [How the Node gets its provider ID](#how-the-node-gets-its-provider-id).
Without OIDC it uses the kubeconfig Secret of the new cluster and has the
rights of that kubeconfig there. With OIDC in the NVKE controller it has an
identity of its own, with the role `nvke:podvm-manager`, which can read and
patch Nodes.

## Availability

The provider gives no guarantee for the quorum of a control plane.

- **The spread over host nodes is a preference.** The pods of one cluster
  prefer different host nodes, see [Placement](#placement). The provider
  sets that rule on each pod and does nothing more. After a rollout or a
  move, two control plane nodes of a cluster can run on one host node, and
  the loss of that host node then costs the quorum of etcd. The provider has
  no signal for that state: no condition, no event and no metric of the
  provider says that two control plane nodes share a host node. Nothing
  moves a node back.
- **Three nodes on one machine show the lifecycle.** The test clusters ran
  their three control plane nodes on one machine. Such a run shows a create,
  a rollout and a replace. It does not show the loss of a host.
- **Etcd volumes on one disk share the disk.** They share its sync time, see
  [The block volumes](#the-block-volumes), and they share its failure.

## Limits

Each limit is read from the code and is not tested.

- **A delete waits with no end when the host node of the pod is gone.** The
  provider removes its finalizer when the pod is gone from the API of the host
  cluster. A pod on a host node that does not answer stays in that API. So
  the delete of the machine waits, and the delete of its cluster with it. The
  wait is there for the address. A virtual machine that still runs must not
  share its address with a new machine. So the delete needs an operator, who
  makes sure that the virtual machine does not run and then removes the pod
  from the API. Do not take the finalizer off the `PodVMMachine` before
  that. The guest can still run on the host node that does not answer, with
  the address of the machine and as its member of etcd. Nothing in the
  provider and nothing in NVKE fences a guest. Today only a person can, on
  the host node: stop the virtual machine there, or turn the host node off.
- **The record of an address is only in the status.** `status.address` of a
  `PodVMMachine` is the one record of its address. A restore of the objects
  from a backup, and a move of the objects to another cluster, give each
  object an empty status and a new UID. Each machine then takes a new address.
  It also reports its own pod with the reason `ResourceConflict`, because the
  pod carries the UID of the old object.
- **A lost volume claim shows only when the provider must make a pod.** The
  provider reads the claims of a machine only then. A claim that goes, or
  that another object replaces, while its pod runs shows when that pod is
  gone. Kubernetes holds a claim that a pod uses, so such a claim goes only
  after its finalizer was removed. A claim that loses its volume while its
  pod runs shows at the same time.
- **The provider does not look into a volume.** The record names the two
  claims. A volume that is wiped or replaced behind a claim that stays is not
  seen, and neither is the content of a volume.
- **A claim that goes before its first pod ever ran counts as lost.** The
  provider writes the record before it makes the first pod, and it cannot see
  whether a guest wrote to a claim. So from the record on a claim that is
  gone is lost state, also for a pod that never started, and the machine
  needs a replace for a volume that was empty. A unit test shows this one.
- **One worker serves the machines of all clusters.** The allocation of
  addresses depends on one worker and on leader election, see
  [When a machine is ready](#when-a-machine-is-ready). The same worker looks
  at the Node of the new cluster for each machine whose pod runs and whose
  Machine has no node reference yet, for at most 5 seconds each time, see
  [How the Node gets its provider ID](#how-the-node-gets-its-provider-id).
  So a machine waits behind the machines before it, and a new cluster that
  does not answer holds each other machine for that time.
- **The message does not carry the state of the container.** A container that
  starts again and again shows as `WaitingForNodeAgent`. A pod that cannot
  pull its image shows as `WaitingForPod`. The cause needs a look at the pod.
- **The provider does not read the paused mark.** It reads neither
  `spec.paused` of the Cluster nor the paused annotation. It makes a lost pod
  again on a paused cluster too.
- **Names end at 63 characters.** The name of the Machine and the name of the
  `PodVMMachine` are label values of the pod, of the volume claims and of the
  copy of the bootstrap Secret. The name of the Machine is also the hostname
  of the node. The API server of the host cluster rejects a longer name, and
  the machine shows `CreateRejected`.
- **A node with no room in any failure domain moves with no end.** An NVKE
  controller with the move changes the failure domain of the Machine after
  each grace period, and the provider makes the pod again each time. Only
  room in a failure domain ends it.
- **The join token of a node that moves for long can end.** A move keeps the
  Machine, so the node keeps its SPIRE join token. The NVKE controller makes
  that token for 1 hour by default, the chart value
  `spiffe.spire.joinTokenTTL`. A node that waits and moves for longer can
  start with a token that is no longer valid.

## What is not covered

The provider ran in test clusters on amd64 and on arm64. No run of the
provider in the form of this page shows these:

- A restart of the container `node` in place after a startup probe that
  fails for 20 minutes, which is what the kubelet does then.
- A reboot of a host node, and the loss of a host node.
- The answer of the provider to a reboot request. No node that got a reboot
  request in these runs was a pod of this provider: the NVKE controller asks
  for the reboot of a worker only, and each node of the provider in these
  runs was a control plane node.
- The reason `CreateRejected` in a cluster.
- A Machine that moves to another failure domain, but for one case. The
  first row of the table in [Placement](#placement) ran in a cluster, for one
  to three machines in each of four rollouts: a pod with no node was deleted
  and made again for the new failure domain. In one rollout a read showed
  that each of its two machines got the record in `status.failureDomain`
  when the new pod had its node. No other row of that table ran in a cluster,
  and no second move of one machine. Their tests use a fake client, with no
  scheduler, no volume and no Cluster API controller.
- Two clusters with the same name in one pod namespace, and a control plane
  Service whose selector the provider sets back. Their tests use a fake
  client, with no load balancer and no controller that fills the endpoints of
  a Service.
- A lost volume claim in another form than a claim that is gone: a claim
  with another UID than the record has, a claim that is being deleted, and a
  claim in the phase `Lost`. And the reason `CRDOutdated`. Their tests use a
  fake client, with no volume and no NVKE controller.

One restart of the container `node` in place ran, on arm64 with a guest that
boots with ACPI. The container of a control plane node ended after a reboot in
the node. The kubelet started it again in the same pod, and the node was Ready
117 s after the reboot.
[Kata on arm64](node-image/README.md#kata-on-arm64) in the README of the node
image has the rest.

One case of a lost volume claim ran, in the CI lane on amd64 and with the
same spec on arm64. The spec read the record of the two claims of one
control plane machine, and deleted its etcd volume claim and its pod. The
provider gave the machine the reason `VolumeClaimLost` and made no claim and
no pod in the minute after it. NVKE then replaced the node, and the new
machine had a record of its own claims.

## Use with the NVKE controller

The NVKE controller takes the two objects on its `infra` path. The shape of the
request:

```json
{
  "controlPlaneEndpoint": {
    "type": "External",
    "external": {"host": "<shared address>", "port": 6443}
  },
  "controlPlaneConfig": {
    "desiredCount": 3,
    "systemReservedMemory": "512Mi",
    "infra": {
      "machineTemplate": {
        "apiVersion": "infrastructure.cluster.x-k8s.io/v1alpha1",
        "kind": "PodVMMachineTemplate",
        "spec": {"template": {"spec": {"image": "...", "resources": {}, "volumes": {}}}}
      }
    }
  },
  "infra": {
    "cluster": {
      "apiVersion": "infrastructure.cluster.x-k8s.io/v1alpha1",
      "kind": "PodVMCluster",
      "spec": {
        "podNamespace": "...", "runtimeClassName": "...", "networkAttachment": {}, "addressRange": {},
        "controlPlaneService": {"annotations": {"metallb.io/loadBalancerIPs": "<shared address>"}}
      }
    }
  }
}
```

This is the shape only, and it is no valid request. The objects with `{}` and
the values with `...` are left out. A complete request is
[`nvke-cluster-request.json`](config/samples/nvke-cluster-request.json), see
[Samples](#samples).

Set `controlPlaneConfig.systemReservedMemory` to a small value. The default is
`16Gi` for the system, with `2Gi` more for Kubernetes. A pod of 6Gi or 8Gi has
less memory than that, and the kubelet does not start.

As a caution, give the new cluster a pod range and a Service range that the
host cluster does not use. The sample has the Service range `10.96.0.0/12`,
which is the default of a host cluster that kubeadm made. This caution is not
a tested fact.

The controller chart grants the NVKE controller the rights for the three kinds
and their CRDs with the values `capi.rbac.create` and `capi.rbac.podvm`.

### Samples

`config/samples/` has a complete set with example values. Each value is a
placeholder for a value of your site.

| File | Content |
|---|---|
| [`podvmcluster.yaml`](config/samples/podvmcluster.yaml) | A `PodVMCluster` with a control plane Service |
| [`podvmmachinetemplate.yaml`](config/samples/podvmmachinetemplate.yaml) | A `PodVMMachineTemplate` for control plane machines |
| [`networkattachmentdefinition.yaml`](config/samples/networkattachmentdefinition.yaml) | A NetworkAttachmentDefinition that takes the address and the hardware address from the pod annotation |
| [`storageclass.yaml`](config/samples/storageclass.yaml) | A storage class for block volumes that binds at the first use |
| [`nvke-cluster-request.json`](config/samples/nvke-cluster-request.json) | An NVKE cluster request that carries the two objects |

A test checks each object of the provider against the schema of its generated
CRD, and that the five files name each other.

### Check the pod network after a create

The NVKE controller does not check the pod network between the nodes. A
cluster can be provisioned, with each node Ready, while pods on two nodes do
not reach each other. So after each create, run one pod on each node of the
new cluster, and call each pod from each pod. `<KUBECONFIG>` is the kubeconfig
of the new cluster.

```bash
export KUBECONFIG=<KUBECONFIG>
kubectl apply -f - <<'EOF'
apiVersion: apps/v1
kind: DaemonSet
metadata: {name: web}
spec:
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      tolerations: [{operator: Exists}]
      containers:
        - name: web
          image: registry.k8s.io/e2e-test-images/agnhost:2.47
          args: [netexec, --http-port=8080]
---
apiVersion: v1
kind: Service
metadata: {name: web}
spec: {selector: {app: web}, ports: [{port: 8080}]}
EOF
kubectl rollout status daemonset/web
for p in $(kubectl get pods -l app=web -o name); do
  for ip in $(kubectl get pods -l app=web -o jsonpath='{.items[*].status.podIP}'); do
    kubectl exec "$p" -- /agnhost connect "$ip:8080" --timeout=3s && echo "$p to $ip ok"
  done
  kubectl exec "$p" -- /agnhost connect web:8080 --timeout=3s && echo "$p to the Service ok"
done
kubectl delete daemonset/web service/web
```

A cluster with four nodes gives 16 lines for the pods and 4 lines for the
Service, each with `ok`. The lines for the Service also show that the name
service of the cluster answers. A pair of pods with no line has no path
between its two nodes. For the causes, see
[Find the cause of a fault](#find-the-cause-of-a-fault).

### Roll to a new image

A machine never gets a new image or a new size. To change one of them for the
control plane nodes, send the whole machine template again with the new value.
`<API_URL>` and the API token are described in
[Manage node pools](../docs/workload-clusters/node-pools.md).

```bash
curl -X PATCH "<API_URL>/api/clusters/<CLUSTER_ID>" \
  -H 'Content-Type: application/json' \
  -d '{"controlPlaneConfig": {"infra": {"machineTemplate": {
        "apiVersion": "infrastructure.cluster.x-k8s.io/v1alpha1",
        "kind": "PodVMMachineTemplate",
        "spec": {"template": {"spec": {
          "image": "registry.example.com/nvke/podvm-node:1.36.4-2",
          "resources": {"cpu": "4", "memory": "8Gi"},
          "volumes": {
            "var": {"storageClassName": "block-storage", "size": "40Gi"},
            "etcd": {"storageClassName": "block-storage", "size": "10Gi"}
          }
        }}}
      }}}}'
```

The request carries the whole template. So it has each field that the control
plane nodes have now with the same value, and the field that changes with its
new value. The fields are these:

- `image`.
- `imagePullPolicy`, when the cluster sets one.
- `resources`, with `cpu` and `memory`.
- `volumes`, with the storage class and the size of `var` and of `etcd`.

The machine templates in the host cluster have the values that the nodes have
now:

```bash
kubectl get podvmmachinetemplates --all-namespaces -o yaml
```

The new image must be in its place before the request. Each new pod gets the
image by the pull policy of the template:

- With `Always` or `IfNotPresent`, the image is in a registry that each host
  node can pull from.
- With `Never`, the image is in the image store of each host node.

The NVKE controller then replaces each control plane node whose template
differs from the new one, one node at a time. The rules are those of step 1 in
[Upgrade the control plane](../docs/workload-clusters/upgrade.md#upgrade-the-control-plane):
`enableCPNodeRecycling` must be on, and with `maxSurge: 1` each new node comes
before an old one goes. The NVKE controller refuses the request for a cluster
with no shared endpoint, see
[What the NVKE controller needs](#what-the-nvke-controller-needs).

Each new node is a new Machine with a new pod, two new volumes and a new
address. So a rollout with `maxSurge: 1` needs one free address in the range
and two free volumes. The address of an old node is free, and its two claims
are deleted, when its `PodVMMachine` is gone.

With volumes that stay on one host node, the room must be in the right
failure domain. The NVKE controller gives the new node of a step the failure
domain of the node that the step replaces. So each failure domain needs room
for two machines, its control plane node and one new node:

- Two volumes for `/var` and two volumes for etcd.
- The CPU and the memory of two pods.

A worker machine of this provider on the same host node needs its two volumes
there too.

Without that room the pod of the new node waits with the reason
`FailureDomainUnavailable`, see [A pod with no place](#a-pod-with-no-place).
The provider reports that state. The rule and its time are those of the NVKE
controller. An NVKE controller with the move changes the failure domain of
the Machine after a grace period, 10 minutes by default, and the provider
makes the pod again for that failure domain. That wait comes again when the
next failure domain has no room either. After a move, two control plane nodes
of the cluster can run on one host node, and nothing moves a node back. The
loss of that host node then costs the quorum of etcd.

### Change the Kubernetes version

A node runs the Kubernetes version that its node image carries. So a new
version needs a node image for that version first. Then one request names
both, the version and the machine template with the new image:

```bash
curl -X PATCH "<API_URL>/api/clusters/<CLUSTER_ID>" \
  -H 'Content-Type: application/json' \
  -d '{"controlPlaneKubernetesVersion": "<K8S_VERSION>",
       "controlPlaneConfig": {"infra": {"machineTemplate": {
        "apiVersion": "infrastructure.cluster.x-k8s.io/v1alpha1",
        "kind": "PodVMMachineTemplate",
        "spec": {"template": {"spec": {
          "image": "registry.example.com/nvke/podvm-node:<K8S_VERSION>",
          "resources": {"cpu": "4", "memory": "8Gi"},
          "volumes": {
            "var": {"storageClassName": "block-storage", "size": "40Gi"},
            "etcd": {"storageClassName": "block-storage", "size": "10Gi"}
          }
        }}}
      }}}}'
```

The request takes the place of step 2 in
[Upgrade the control plane](../docs/workload-clusters/upgrade.md#upgrade-the-control-plane).
The NVKE controller then replaces each control plane node with a node of the
new image. The fields of the request, the place of the image, the rules and
the room are those of [Roll to a new image](#roll-to-a-new-image). The workers
keep their version.

### Replace one node

The NVKE controller refuses the delete of a healthy control plane node when
fewer than three joined control plane nodes would remain. So in a cluster
with three control plane nodes, raise the count first:

1. Set `controlPlaneConfig.desiredCount` to 4, and wait until four control
   plane nodes are joined.
2. Delete the node. The cluster then has fewer nodes than the count, so the
   NVKE controller makes a new node by itself.
3. When the new node is joined, set the count back to 3. The NVKE controller
   removes one node.

The delete needs the ID of the node. This call lists the control plane nodes
of a cluster:

```bash
curl -s "<API_URL>/api/nodes?clusterName=<CLUSTER_NAME>&controlPlane=true" \
  | jq -r '.nodes[] | [.id, .name, .ip, .conditions.kubernetesReady.status] | @tsv'
```

Each line has the ID, the name and the address of one node, and `True` when
the kubelet of the node reports Ready. Run the call again after each step, to
see when a new node is joined and when a node is gone. `<API_URL>` and the API
token are those of [Roll to a new image](#roll-to-a-new-image).

```bash
curl -X PATCH "<API_URL>/api/clusters/<CLUSTER_ID>" \
  -H 'Content-Type: application/json' \
  -d '{"controlPlaneConfig": {"desiredCount": 4}}'

curl -X DELETE "<API_URL>/api/nodes/<NODE_ID>"

curl -X PATCH "<API_URL>/api/clusters/<CLUSTER_ID>" \
  -H 'Content-Type: application/json' \
  -d '{"controlPlaneConfig": {"desiredCount": 3}}'
```

The `DELETE` call prints nothing, and NVKE answers 202. The fourth node and
the new node each need one free address and two free volumes, as each new
node of a rollout does. For the room in a failure domain, see
[Roll to a new image](#roll-to-a-new-image).

One run of these steps, on one machine with nested virtualization, took about
2 minutes for the fourth node, about 4 minutes for the new node after the
delete, and about 1 minute for the removal of one node at the end. In that
run no Machine moved to another failure domain.

The replace of a node after the loss of its host node is not tested. For the
delete of such a machine, see [Limits](#limits).

#### A node that lost a volume claim

A machine with the reason `VolumeClaimLost` has no pod, and the provider
makes none, see [A lost volume claim](#a-lost-volume-claim). NVKE shows the
node as not ready and does not show why. The reason is on the `PodVMMachine`
and on the Machine:

```bash
kubectl get podvmmachines --all-namespaces \
  -o custom-columns='NAME:.metadata.name,REASON:.status.conditions[?(@.type=="Ready")].reason'
```

Such a node needs no change of the count first. The rule above is for a
healthy node, and the NVKE controller takes the delete of a control plane
node that it shows as not ready. Send the delete with `forceUnreachable`,
because no node agent answers:

```bash
curl -X DELETE "<API_URL>/api/nodes/<NODE_ID>" \
  -H 'Content-Type: application/json' \
  -d '{"forceUnreachable": true}'
```

The cluster then has fewer nodes than the count, and the NVKE controller
makes a new node by itself, with a new Machine, a new address and two new
claims. The provider deletes what is left of the old machine: the claim that
still exists and the copy of the bootstrap Secret.

A cluster with one control plane node cannot do this. The NVKE controller
refuses the delete of the last joined control plane node, and no other node
has the data of etcd. There the loss of a volume claim is the loss of the
cluster.

These steps are from the code of the NVKE controller and of the provider. No
run shows them.

### Fill a failure domain in a test

This test shows the report of the provider and the rule of the NVKE controller
for it, see [A pod with no place](#a-pod-with-no-place). It needs a host
cluster in which each failure domain is one host node, and each host node has
a fixed count of volumes of the storage class. Run it after each other test
with a rollout, because the NVKE controller marks the failure domain for 3
hours after it.

1. Pick a host node that runs one control plane pod of the cluster, and take
   its free volumes. A pod with two volume claims does that. `<POD_NAMESPACE>`
   is the pod namespace of the cluster, and `<HOST_NODE>` is the name of the
   host node. The storage class and the sizes are those of the machine
   template. A host node with more free volumes needs more claims.

   ```bash
   kubectl -n <POD_NAMESPACE> apply -f - <<'EOF'
   apiVersion: v1
   kind: PersistentVolumeClaim
   metadata: {name: blocker-var}
   spec:
     storageClassName: block-storage
     volumeMode: Block
     accessModes: [ReadWriteOnce]
     resources: {requests: {storage: 40Gi}}
   ---
   apiVersion: v1
   kind: PersistentVolumeClaim
   metadata: {name: blocker-etcd}
   spec:
     storageClassName: block-storage
     volumeMode: Block
     accessModes: [ReadWriteOnce]
     resources: {requests: {storage: 10Gi}}
   ---
   apiVersion: v1
   kind: Pod
   metadata: {name: blocker}
   spec:
     nodeSelector: {kubernetes.io/hostname: <HOST_NODE>}
     containers:
       - name: pause
         image: registry.k8s.io/pause:3.10
         volumeDevices:
           - {name: var, devicePath: /dev/blocker-var}
           - {name: etcd, devicePath: /dev/blocker-etcd}
     volumes:
       - {name: var, persistentVolumeClaim: {claimName: blocker-var}}
       - {name: etcd, persistentVolumeClaim: {claimName: blocker-etcd}}
   EOF
   ```

2. Roll the control plane to a new image, see
   [Roll to a new image](#roll-to-a-new-image). A second name for the image
   that the nodes run is enough.
3. Read the reason of each machine, and run the command again from time to
   time:

   ```bash
   kubectl get podvmmachines --all-namespaces \
     -o custom-columns='NAME:.metadata.name,POD:.status.podName,REASON:.status.conditions[?(@.type=="Ready")].reason'
   ```

4. At the end, free the volumes:

   ```bash
   kubectl -n <POD_NAMESPACE> delete pod/blocker pvc/blocker-var pvc/blocker-etcd
   ```

The new machine for the full host node shows the reason
`FailureDomainUnavailable`, and its pod stays pending. An NVKE controller with
the move changes the failure domain of the Machine after its grace period, and
the provider makes the pod again on another host node. The rollout then goes
on.

The wait can come again, up to three times in a cluster with three failure
domains. A new node of the rollout can start on a host node whose old node
has not left yet, and that host node is full then. The limit of three is
from the code of the NVKE controller. In four runs of this test the wait came
one to three times. How often it comes depends on where the control plane
nodes run at the start. Each move came about 10 minutes after the report, and
each rollout ended.

At the end of a run with two waits one host node ran two control plane nodes
of the cluster, and one host node ran none. At the end of two runs with three
waits each host node ran one.

## What the NVKE controller needs

The chart values that the NVKE controller needs for this provider are in
[Pod VM](../docs/site-bootstrap/infrastructure-providers.md#pod-vm) of the
infrastructure providers page: the `infra` provider, the rights for the three
kinds, node attestation with a join token, and the reboot setting. The same
section says what the provider needs where the NVKE controller has OIDC on.

### What this provider needs from NVKE

The provider builds and passes its tests with no other change. A cluster of
the NVKE controller with this provider needs six behaviors that are not part
of the provider. Each one is a change of the NVKE controller or of the node
agent with its own review. In a build that does not have the change, the
behavior is absent.

| Behavior | Needs | Without it |
|---|---|---|
| The cluster request takes `controlPlaneEndpoint` | An NVKE controller with the request field `controlPlaneEndpoint`, as an object with `type` and `external` | The endpoint of a cluster is the address of its first control plane node, and the control plane Service is not used |
| The node agent writes the file of the control plane endpoint gate | A node agent with the control plane endpoint gate, and a node image that tells it the gate file | The readiness probe follows `/readyz` only, so a node leaves the Service when its API server stops and not before |
| The NVKE controller moves a control plane node that waits with `FailureDomainUnavailable` to another failure domain, and keeps its Machine | An NVKE controller with the move of a pending control plane node, which reads this reason for a provider on the `infra` path | The node waits where it is |
| A control plane node joins after the first control plane node of the cluster is replaced or starts again | A node agent with the fix that builds the config of the kubeadm step `upload-certs` on each control plane node | kubeadm takes the address of the default route, which is on the first interface of a pod. The certificate of the API server does not have that address, so the step fails, and no node joins |
| A control plane node joins after etcd encryption was turned on for a cluster that exists | A node agent with the fix that leaves the `kubeadm-config` ConfigMap as it is when etcd encryption is turned on | The kubelet of the new node refuses the pod of the API server, and the node does not join |
| The provider sets the provider ID of a Node in a cluster with OIDC | A chart of the NVKE controller with the role `nvke:podvm-manager` for the identity of the provider, which `capi.rbac.podvm` renders | The new cluster does not know the provider. The read of the Node is rejected, and no Node gets its provider ID |

## What must match

A node of this provider is made of parts that are built apart. The table has
each part, what must match, and where its pin is today. A path that starts
with `controller/`, `agent/` or `make/` is from the root of the repository.
Each other path is in this folder. Nothing in the provider checks that the
parts match, but for the CRD.

| Part | What must match | The pin of today |
|---|---|---|
| The provider and its CRDs | The image of the provider and the manifests of `config/` are from one tree. With an older `PodVMMachine` CRD a new machine has the reason `CRDOutdated` | No image and no manifest is published. Both come from the tree, see [Install](#install) |
| The Kubernetes version of a node | A node runs the version of its node image, so each version needs an image | `CAPD_KINDEST_NODE_TAG` in `controller/hack/capd-kindest-node/build-image.sh` |
| The node agent | The node image has the node agent of the tree that built it. The NVKE controller reads its version, and the agent needs the changes of [What this provider needs from NVKE](#what-this-provider-needs-from-nvke) | `agent/`, with the version of `git describe`, see [The base image](node-image/README.md#the-base-image) |
| The layout of the bootstrap data | The provider mounts the key `value` of the Secret copy at `/etc/podvm/bootstrap`. The program `podvm-bootstrap` of the node image reads it there, as the cloud-config of the NVKE controller | `bootstrapMountPath` and `bootstrapDataKey` in `controllers/machine_resources.go`, and `node-image/bootstrap/` |
| The readiness program | The readiness probe of a control plane pod runs `/usr/local/bin/podvm-endpoint-ready`, and the node image has the program at that path | `endpointReadyCommand` in `controllers/machine_resources.go`, and `node-image/podvm-endpoint-ready` |
| The rest of the pod contract | The device paths, the environment and the ports of [The pod](#the-pod) | The constants at the top of `controllers/machine_resources.go`, and [The contract with the provider](node-image/README.md#the-contract-with-the-provider) |
| The guest kernel | The kernel of the Kata release, with the 11 options that a node needs on top | `node-image/kernel/ovs.conf` and `node-image/kernel/sockdiag.conf`, and `KATA_KERNEL_VERSION` in `controller/hack/podvm-kind/kata-guest-source.sh` |
| The Kata agent | A guest image whose Kata agent has the two changes for a container that runs systemd | `KATA_AGENT_REPO`, `KATA_AGENT_BRANCH` and `KATA_AGENT_COMMIT` in `controller/hack/podvm-kind/kata-guest-source.sh` |
| The runtime handler and its settings | Kata Containers with its Rust runtime and Cloud Hypervisor, and a handler that names the guest kernel and the guest image, with direct I/O for block volumes, the memory overhead and `privileged_without_host_devices = true` | `KATA_VERSION` in `controller/hack/podvm-kind/kata-guest-source.sh`, and `controller/hack/podvm-kind/kata-deploy-values.yaml` |
| The additions for arm64 | A Kata installer image with the configuration of Cloud Hypervisor for the Rust runtime, a guest that boots with ACPI, and a node image that waits for a right clock | `controller/hack/podvm-kind/kata-deploy-image.sh`, `controller/hack/podvm-kind/kata-deploy-values-arm64.yaml`, and `node-image/clock/` |
| The second network of the host cluster | Multus, and a network attachment that takes the address and the hardware address from the pod annotation | `MULTUS_VERSION` and `CNI_PLUGINS_VERSION` in `controller/hack/podvm-kind/up.sh`, and `config/samples/networkattachmentdefinition.yaml` |
| The block volumes of the host cluster | A storage class for block volumes that binds at the first use | `LOCAL_STATIC_PROVISIONER_VERSION` in `controller/hack/podvm-kind/up.sh`, `controller/hack/podvm-kind/local-static-provisioner-values.yaml`, and `config/samples/storageclass.yaml` |
| The load balancer of the host cluster | A load balancer that gives a Service a fixed address | `METALLB_VERSION` in `controller/hack/podvm-kind/up.sh`, and `controller/hack/podvm-kind/metallb.yaml` |
| Cluster API | Core that serves `cluster.x-k8s.io/v1beta2` | `CAPI_VERSION` in `make/tool-versions.mk`, and `sigs.k8s.io/cluster-api` in `go.mod` |

The pins of the host cluster are those of the kind host cluster of
[controller/hack/podvm-kind](../controller/hack/podvm-kind/README.md). Each
test of the provider used such a host cluster. [Install](#install) and
[the README of the node image](node-image/README.md) say what each part must
give.

The spec of a `PodVMMachine` cannot change, but what its pod runs in can. The
RuntimeClass, its handler, the guest kernel and the guest image belong to the
host cluster, and a machine knows the RuntimeClass by its name only. So a
change of one of them reaches a machine when its next pod starts, after a
lost pod or a reboot request. A container that starts again in the same pod
stays in the same guest.

## Install

### What the host cluster needs

- Cluster API core that serves `cluster.x-k8s.io/v1beta2`.
- A Kata RuntimeClass. Its guest kernel must have what a node of the new
  cluster uses: Open vSwitch and Geneve for the pod network, and socket
  diagnostics with the destroy operation, which the node agent uses to close
  the connections of a node.
- A Kata agent with two changes for a container in which systemd runs. No
  release of Kata Containers has them, and Kata Containers 4.4.0 needs both.
  - The exec change. The agent can then run a program in the container. The
    readiness probe of a control plane pod is such a call. Without the change
    no control plane pod gets ready.
  - The kill change. The agent can then kill the container. Without the
    change the delete of a pod ends only when the runtime gives up.
- On arm64 with Cloud Hypervisor, a guest of the runtime class that boots
  with ACPI, and a node image that waits for a right clock. With a device
  tree, the default there, the guest gets no event for a block volume, and a
  pod with one does not start. A guest with ACPI has no RTC, so its clock is
  wrong in the first seconds after its boot.
  [The Kata agent](node-image/README.md#the-kata-agent) in the README of the
  node image describes the two changes of the agent, and
  [Kata on arm64](node-image/README.md#kata-on-arm64) has the kernel
  parameters for ACPI and the wait for the clock.
- Multus, and a NetworkAttachmentDefinition that takes the address and the
  hardware address from the pod annotation. See
  [The node network](#the-node-network).
- A storage class for block volumes. See
  [The block volumes](#the-block-volumes).
- A pod namespace that allows privileged pods. The container `node` is
  privileged.
- A runtime handler with `privileged_without_host_devices = true`, so that
  the privileged container gets no device of the host node. See
  [Isolation](#isolation).
- For the control plane Service: a load balancer for Services of the type
  `LoadBalancer` that can give a fixed address.

[controller/hack/podvm-kind](../controller/hack/podvm-kind/README.md) brings up
a kind cluster with all of these on one machine.

### The node network

Each pod has a second interface, `net1`, on the node network. Its address is
the address of the node. The NVKE controller calls the node agent there, and it
sets the same address as the node address of the kubelet and as the advertise
address of the API server.

The network attachment must take the address and the hardware address from the
pod annotation. For the bridge plugin that is the capabilities `ips` and `mac`
with the static address plugin, as in the
[sample](config/samples/networkattachmentdefinition.yaml). The sample sets no
gateway and no masquerade, so the default route of a pod stays on its first
interface.

The node network must connect these, with no address translation between them:

- The pods of one cluster on all host nodes. A bridge that is not connected
  between the host nodes joins only the pods of one host node.
- Each worker of the cluster. The control plane nodes and the workers call each
  other at their node addresses, and the pod network of the cluster runs
  between these addresses.
- The NVKE controller, which calls port 15005 of each node address.

On `net1` a pod has the prefix length of the node network,
`addressRange.prefixLength`. So it reaches each address of the node network
directly, and the sample gives it no route there to an address outside of it.

#### Why a second interface

The NVKE controller stores one address for a node, and it stores it one time.
It uses that address for four things:

- The call to the node agent.
- The node address of the kubelet.
- The advertise address of the API server.
- The one address that it accepts in the serving certificate of the kubelet.

So the address must stay the same for the life of the Machine, and it must be
on an interface of the guest. The kubelet does not accept a node address that
is on no interface of the node. The address of the first interface of a pod
does not stay. A new pod for the same machine gets a new one.

The address of a LoadBalancer Service for each pod stays, and it is not
enough. A test with pods that were made by hand gave each node such an
address as a second address in the guest. Two things failed in that test:

- No pod traffic passed between two control plane nodes. A packet through a
  Service arrives with another source address, so the tunnel port of the
  receiver does not accept it. The guest kernel of that test also had no
  Open vSwitch, which alone stops the tunnels.
- etcd needed two more settings, a listen on all addresses and the flag
  `peer-skip-client-san-verification`.

With a fixed address on a second interface, and no address translation, the
pod traffic passed between the control plane nodes, and etcd ran with the
defaults of kubeadm.

### The block volumes

Each machine has two volume claims, `<name>-var` and `<name>-etcd`, with the
volume mode `Block` and the access mode `ReadWriteOnce`. The machine template
names the storage class and the size of each. The node image makes the
filesystems.

The volumes are raw block volumes because of the root filesystem of a Kata
container. It is a filesystem that the host node shares with the guest. The
container runtime of the node keeps its images under `/var` on an overlay
filesystem, and an overlay filesystem does not work on that shared
filesystem. A raw block volume is a disk of the guest, with a filesystem of
its own.

etcd writes to such a volume with a small cost. The numbers are from tests on
one machine, with Kata Containers 4.4.0, Cloud Hypervisor and pods that were
made by hand, not by this provider:

- Each sync of the guest reached the disk. The device got about as many
  flushes from a Kata pod as from a pod of the runtime `runc`.
- A sync in the Kata pod took 1.15 times the time of a sync in the `runc`
  pod, as a mean on the same device.

The storage class must give:

- Block volumes. With a class that gives only filesystem volumes the claims
  stay pending.
- Binding at the first use, `volumeBindingMode: WaitForFirstConsumer`, when a
  volume stays on one host node. The scheduler then picks a host node in the
  failure domain of the machine first, and the volume follows. With immediate
  binding the volume can be on a host node outside the failure domain, and the
  pod never gets a node.
- An empty volume for each new machine. The provider deletes the two claims
  with the machine and wipes nothing. What happens to the volume then is the
  reclaim policy of the class. A volume that is kept is `Released`, and no new
  claim binds to it before someone cleans it and makes it available again.
- A disk of its own for each etcd volume, or a disk that is fast enough for
  all of them. In the tests above, the etcd volumes of three control plane
  nodes were on one disk. The 99th percentile of the sync time of etcd was
  then 10.7 to 11.7 ms, and 7.8 ms with one control plane node. Three write
  streams at one time had the same sync time in Kata pods and in `runc` pods,
  which points to the disk and not to Kata.

A volume that stays on one host node ties the machine to that node: a new pod
for the same machine runs there again. When no host node of the failure domain
has a free volume, the scheduler cannot place the pod, and the machine reports
`FailureDomainUnavailable`, see [A pod with no place](#a-pod-with-no-place).

[`config/samples/storageclass.yaml`](config/samples/storageclass.yaml) is a
class for volumes that an operator makes by hand. A CSI driver that makes block
volumes on demand has its own class.

### Build and push the image

No image of the provider is published. Build it and push it to a registry that
the host cluster can pull from. From the repository root:

```bash
REPO=registry.example.com/nvke/cluster-api-provider-podvm
make -C cluster-api-provider-podvm docker-push-arch IMG_REPO="$REPO" PUSH_TAGS=v0.1.0 ARCH=amd64
make -C cluster-api-provider-podvm docker-push-arch IMG_REPO="$REPO" PUSH_TAGS=v0.1.0 ARCH=arm64
make -C cluster-api-provider-podvm docker-manifest IMG_REPO="$REPO" PUSH_TAGS=v0.1.0
```

`docker-push-arch` builds one architecture and pushes it as
`<repo>:<tag>-<arch>`. Run it on a machine of that architecture, or with a
builder that can build it. `docker-manifest` joins the two into `<repo>:<tag>`.
For a host cluster with one architecture, run the first command only and use
the tag `v0.1.0-amd64` below.

`make docker-build` pushes nothing. It writes an OCI archive for both
architectures to `out/cluster-api-provider-podvm.oci.tar`.

### Render and apply the manifests

```bash
CONTROLLER_IMG="$REPO:v0.1.0" cluster-api-provider-podvm/hack/release-manifests.sh
kubectl apply -f cluster-api-provider-podvm/out/infrastructure-components.yaml
kubectl -n podvm-system rollout status deployment/podvm-controller-manager
```

The manifests hold the three CRDs, the RBAC and the Deployment
`podvm-controller-manager`, in the namespace `podvm-system`.
`out/infrastructure-components.yaml` and `out/metadata.yaml` are also the
artifacts for a clusterctl provider repository.

Apply the manifests again with each new version of the provider, and not
only the image. An API server drops a status field that its CRD does not
have, and it reports no error. So the provider reads `status.volumeClaims`
back after it wrote it. With an older `PodVMMachine` CRD a new machine has
the reason `CRDOutdated` and gets no pod, until the manifests are applied.

`kubectl apply -k cluster-api-provider-podvm/config/default` installs the same
objects with the placeholder image
`docker.io/library/cluster-api-provider-podvm:latest` and the pull policy
`IfNotPresent`. It gives a running provider only where that image is already in
the image store of the node, for example in a local test cluster that loads the
image.

## Find the cause of a fault

For a machine that is not ready, read the reason and the message of its
`Ready` condition first, see
[Reasons of the Ready condition](#reasons-of-the-ready-condition). The table
below has faults that show in another way. Each one was seen in a test
cluster, but for the last row, which is from the code.

| Symptom | Cause | What to do |
|---|---|---|
| No control plane pod gets ready, and `kubectl exec` into a pod fails | The Kata agent of the guest image cannot run a program in a container in which systemd runs. The readiness probe is such a call | Use a guest image with a Kata agent that has the change for it, see [What the host cluster needs](#what-the-host-cluster-needs) |
| The delete of a pod takes much longer than the grace period of 20 seconds | The Kata agent of the guest image cannot kill a container in which systemd runs. The pod ends when the runtime gives up | Use a guest image with a Kata agent that has the change for it, see [What the host cluster needs](#what-the-host-cluster-needs) |
| The hypervisor of a pod is killed at a write burst in the guest | The hypervisor runs in the cgroup of the pod. Without direct I/O it writes a block volume through the page cache of the host node, and those pages count in that cgroup | Set `block_device_cache_direct = true` in the Kata configuration of the handler |
| The hypervisor of a pod is killed when the guest uses all of its memory | The memory overhead of the RuntimeClass is too small for the hypervisor | Give the RuntimeClass more memory overhead |
| The kubelet of a node does not start | The NVKE controller reserves more memory for the system and for Kubernetes than the guest has | Set `systemReservedMemory` in the request, see [Use with the NVKE controller](#use-with-the-nvke-controller) |
| `ss -K` in a node ends with the exit code 0 and closes nothing | The guest kernel has no socket diagnostics with the destroy operation. The node agent then counts a connection as closed that is still open | Build the guest kernel with `INET_DIAG`, `INET_TCP_DIAG` and `INET_DIAG_DESTROY` |
| A cluster is provisioned, each node is Ready, and pods on two nodes do not reach each other | The NVKE controller does not check the pod network between the nodes. The guest kernel has no Open vSwitch or no Geneve, or the node network does not connect the nodes with no address translation | Run the check of [Check the pod network after a create](#check-the-pod-network-after-a-create) after each create. Then check the guest kernel and [The node network](#the-node-network) |
| A reboot request takes about 30 minutes | The NVKE controller tries a reboot in the guest first. That is a restart of the container in place, so the virtual machine stays and the boot ID does not change | Turn that reboot off, see [What the NVKE controller needs](#what-the-nvke-controller-needs) |
| A node stays not ready in NVKE after its pod was lost, and no new pod comes | A volume claim of the machine is lost, and the `PodVMMachine` has the reason `VolumeClaimLost`. The provider makes no empty claim, because the node would start with no state | Replace the node, see [A node that lost a volume claim](#a-node-that-lost-a-volume-claim) |

[The README of the node image](node-image/README.md) has the causes on the
Kata side and the settings of the handler and of the RuntimeClass.

## What a supported preview needs

This is the open work between the provider as it is and a preview with
support. The list has no order.

- **Recovery and data safety.** A way to fence the guest of a machine whose
  host node does not answer. A restore, and a move, of the management objects
  that keeps the address and the record of each machine. A way to see a
  volume that was wiped or replaced behind its claim.
- **Identity.** A new identity for a node that was away for longer than its
  join token lives. Rights of the provider that are held to the namespaces
  that it works in.
- **Availability.** A signal for two control plane nodes of a cluster on one
  host node, and a way back. Tests of a lost host node, of a lost zone and of
  a lost volume.
- **Storage.** The sync time of etcd on the storage of a site, under the
  churn of many clusters.
- **Artifacts.** One list of the versions that belong together, in place of
  the pins of [What must match](#what-must-match). An owner for the guest
  kernel and for the node image.
- **Operations.** A condition for each of four states: the infrastructure is
  made, the node agent is reachable, the Node is ready, the API server
  serves. Events, and metrics of the provider.
- **Isolation and scale.** Many clusters over many namespaces. Policy tests
  on both networks of a pod. The queue of the one worker when the API servers
  of new clusters do not answer.

## Regenerating

The module pins `controller-gen`. Generate the deepcopy implementations, CRDs,
and controller RBAC with:

```bash
make -C cluster-api-provider-podvm generate manifests
```

Commit the generated files. `generate-check` fails when they are stale.
