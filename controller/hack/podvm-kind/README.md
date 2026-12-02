# Kind host cluster for the pod VM provider

`cluster-api-provider-podvm` runs each control plane node of a tenant cluster as
a Kata pod of the cluster that runs Cluster API. The provider needs four things
from that host cluster: a Kata runtime class, a node network through Multus, a
load balancer and block storage. A site brings its own. This folder gives the
same set on one Linux machine, in a kind cluster, so that the
`controller/deploy/podvm-e2e` deploy path can run there.

| File | What it is |
|---|---|
| `up.sh` | Brings the host cluster up, step by step. Its header lists the steps |
| `down.sh` | Removes what `up.sh` made |
| `detach-loop.sh` | Detaches a loop device of a volume, with a loop device that a kubelet left on it. `down.sh` calls it |
| `loop-devices.sh` | Prints the loop devices of the volume files of one host cluster, by the file and not by its path. `up.sh` and `down.sh` call it |
| `kind.yaml` | The kind cluster: one control plane node and three workers |
| `kata-deploy-values.yaml` | Values for the `kata-deploy` chart: the runtime class `kata-podvm` |
| `kata-deploy-values-arm64.yaml` | What differs on arm64: the kata-deploy image, because the one of Kata 4.4.0 has no Cloud Hypervisor configuration for arm64, and the kernel parameters with which the guest boots with ACPI |
| `kata-deploy-image.sh` | Builds that image on arm64: the image of Kata with the one configuration file more |
| `kata-guest-source.sh` | The sources of the guest kernel and of the guest image of section 1, as names that a script reads |
| `metallb.yaml` | The address pool of the control plane Service |
| `local-static-provisioner-values.yaml` | Values for the local static provisioner: the storage class `podvm-block` |
| `SCENARIOS.md` | Ten scenarios for the cluster of this page, each with its commands and a pass rule |

This page is for the defaults of `up.sh`. The script reads more variables than
this page names, and its first lines have each of them. The page has the names
`podvm` and `kind-podvm` as fixed text, and `kata-deploy-values-arm64.yaml` has
the tag `4.4.0` as fixed text. A run with another cluster name or another
version of Kata must change those too.

## What this folder needs from NVKE

This folder and the two examples under `cli/examples` need
`cluster-api-provider-podvm` and its node image in the tree. A run of this
page also needs each change below. Each one is a change of the NVKE
controller, of the node agent or of the simulator, with its own review.

| Need | Without it |
|---|---|
| The request field `controlPlaneEndpoint` of the cluster request | `nvkectl` refuses `cli/examples/podvm-cluster.yaml`, because it takes no field that the request type does not have. The test that decodes the examples fails for that file |
| The control plane endpoint gate of the node agent. The agent takes a node out of the control plane Service before it restarts the API server or etcd on the node | A node leaves the Service when its API server stops and not before. A call of the API of the cluster can then fail during a rollout or an upgrade |
| The move of a pending control plane node. The NVKE controller moves a control plane node that waits with `FailureDomainUnavailable` to another failure domain, and keeps its Machine | The node waits where it is, and a rollout that needs a full kind worker does not end |
| A fix of the node agent. It builds the configuration for the upload of the certificates on each control plane node | No control plane node joins after the first node is gone, because the node address of a pod is on its second interface |
| A fix of the node agent. It does not write `kubeadm-config` when etcd encryption is turned on | No control plane node joins after etcd encryption is turned on |
| A fix of the simulator. It waits for systemd in the container of a worker before it runs the start commands of the worker | A worker of the simulator can fail at its start |

## What the machine needs

- Linux on amd64 or arm64 with `/dev/kvm`. In a virtual machine, nested
  virtualization must be on. This page is tested on amd64 and on arm64.
- Docker 28 or newer with `buildx`, `kind`, `kubectl`, `helm` and `clusterctl`.
- `git`, Go, a C compiler and `make`, for the builds. The node image README
  lists what its kernel build needs more.
- `python3`, `curl`, `jq`, `tar` and `zstd`. The scripts and the commands of
  this page call them.
- The versions that this repository is tested with: `make/tool-versions.mk`
  pins `kind`, `kubectl`, `helm` and Cluster API, which is also the version of
  `clusterctl`, and `go.work` pins Go.
- `sudo` rights, for `modprobe`, `sysctl` and `losetup`.
- A machine where a container reaches the internet. A kind node installs one
  package and pulls images, and a node of the tenant cluster pulls images.
- About 18 Gi of memory for a cluster of three control plane nodes of 6 Gi and
  one worker, with the host cluster and the management plane. A rollout adds a
  fourth control plane node, and a run with three workers used 25 Gi.
- 87 to 92 G of disk for the builds, the images in the kind nodes and one
  cluster. The six volume places of 28 G are sparse files and held about 7 G.
  Each more node image takes 14 to 16 G in the four kind nodes. A run with a
  second node image and three workers used 118 to 121 G at its fullest.
- A machine of the size that ran. This page ran on one virtual machine on
  amd64 with 64 CPUs and 251 Gi of memory, and on one machine on arm64. The
  memory numbers above are from amd64, which used more. Each disk number is
  the range of one run on amd64 and one run on arm64. A smaller machine never
  ran.

One way to get Go, `kind`, `kubectl`, `clusterctl` and `helm` at the versions
of the pins, on amd64:

```bash
curl -fsSL -o go.tgz https://go.dev/dl/go1.27.4.linux-amd64.tar.gz
tar -C <folder> -xzf go.tgz
curl -fsSL -o kind https://kind.sigs.k8s.io/dl/v0.32.0/kind-linux-amd64
curl -fsSL -o kubectl https://dl.k8s.io/release/v1.36.0/bin/linux/amd64/kubectl
curl -fsSL -o clusterctl https://github.com/kubernetes-sigs/cluster-api/releases/download/v1.13.6/clusterctl-linux-amd64
curl -fsSL -o helm.tgz https://get.helm.sh/helm-v4.2.4-linux-amd64.tar.gz
```

`<folder>` is a folder of your choice, and Go is then in `<folder>/go`. Make
`kind`, `kubectl` and `clusterctl` runnable, take `helm` out of `helm.tgz`,
and put the four programs and `<folder>/go/bin` on the search path.
`make/tool-versions.mk` has the SHA-256 of `kind`, `kubectl` and `clusterctl`
for both architectures. go.dev and get.helm.sh have the checksums of their
files. If a pin moved, take its version in the place of the one of this
block.

On arm64 write `arm64` in the place of `amd64` in each line. The line of Go
ran in that form on arm64. The four other lines did not run in that form. A
run on arm64 took the same versions for arm64 from the release pages.

Check the machine before the first build:

```bash
ls -l /dev/kvm
docker version --format '{{.Server.Version}}' && docker buildx version
docker run --rm busybox:1.36 wget -q -O /dev/null https://github.com && echo "a container reaches the internet"
```

The commands show the device, a Docker version of 28 or more, a `buildx`
version, and the last line, after a note of `wget` that it does not check TLS
certificates. With no last line, a container does not reach the
internet, and no step of this page works.
[Known obstacles](#known-obstacles) names two causes.

The commands of this page and of the pages that it links write to these
places outside the tree:

- `~/kata-kernel`, the build of the guest kernel.
- `~/kata-containers`, the Kata tree with the agent changes.
- `~/.local/state/podvm-kind`, the guest kernel, the guest image and the
  files of `up.sh`.
- `/tmp/kata-out`, the output of the guest image build.
- `~/podvm-try`, the files of the scenarios.
- `~/.kube/config`, where `kind` adds the context `kind-podvm`.
- `~/.config/nvkectl/config.yaml`, where `nvkectl` adds the site `podvm`.

The commands are written for a machine where this page did not run before.
If an earlier run left one of these folders, remove it first. The two files
can hold the contexts and the sites of other clusters, so they stay.

## The addresses

`up.sh` makes a second Docker network, `podvm-nodenet`, for the node network.
Each kind node gets an interface on it and a bridge, `br-nodenet`.

| Range | Who has it |
|---|---|
| `172.28.0.0/24` | Docker: the kind nodes and the workers of the simulator |
| `172.28.1.0/24` | The provider: the node address of each control plane pod |
| `172.28.255.200` to `172.28.255.250` | MetalLB: the control plane Service |

The examples use `172.28.255.220` as the control plane endpoint.

## What the run downloads

Each input is public. No step needs an account or a secret.

| What | Version | Where the version is |
|---|---|---|
| The source of Kata Containers and of the guest kernel | 4.4.0 and v6.18.62 | The node image README, "The guest kernel" |
| The Kata tree with the agent changes | The branch `integration/control-plane-kata-pods` | Section 1 of this page |
| The Rust toolchain and the packages of the guest image build | Those of the Kata tree | The Kata tree. The build runs in containers |
| The SPIRE agent and the OVN-Kubernetes packages of the base image | Those of the script | `controller/hack/ci/prepare-capd-bundles.sh` |
| The image `kindest/node` | v1.36.4 | `kind.yaml` |
| The package `dbus`, in each kind node | That of the kind node | `up.sh`, the step `nodes` |
| The CNI plugins | v1.10.0 | `up.sh`, `CNI_PLUGINS_VERSION` |
| Multus | v4.3.2 | `up.sh`, `MULTUS_VERSION` |
| The `kata-deploy` chart and its image | 4.4.0 | `up.sh`, `KATA_VERSION` |
| The MetalLB chart | 0.16.2 | `up.sh`, `METALLB_VERSION` |
| The chart of the local static provisioner | 2.10.0 | `up.sh`, `LOCAL_STATIC_PROVISIONER_VERSION` |
| Cluster API and cert-manager | The pin `CAPI_VERSION` | `make/tool-versions.mk` |
| CAPNICo, as a Go module | The pin of the module | `controller/go.mod` |
| The charts of SPIRE, of the SPIRE CRDs and of Temporal | 0.30.1, 0.6.1 and 0.74.0 | The `release.yaml` files of `controller/deploy/podvm-e2e` |
| The image `busybox:1.36` | 1.36 | The checks of this page |

Each chart also pulls the images that it names.

## 1. Build the guest kernel and the guest image

[The node image README](../../../cluster-api-provider-podvm/node-image/README.md#what-the-host-cluster-and-kata-must-give)
says what the feature needs from Kata Containers 4.4.0, and why: a guest kernel
with eleven more options, and a Kata agent with two changes. `up.sh` reads both
as files of one directory:

```bash
export KATA_GUEST_DIR="${HOME}/.local/state/podvm-kind/kata-guest"
mkdir -p "${KATA_GUEST_DIR}"
```

`vmlinux` is the guest kernel.
[The guest kernel](../../../cluster-api-provider-podvm/node-image/README.md#the-guest-kernel)
of that README has the build, which leaves its shell in `~/kata-kernel`. Run
the build, then copy its result in a shell that has `KATA_GUEST_DIR`:

```bash
cp ~/kata-kernel/out/opt/kata/share/kata-containers/vmlinux-6.18.62-211 "${KATA_GUEST_DIR}/vmlinux"
grep -c -E '^CONFIG_(OPENVSWITCH|INET_DIAG_DESTROY)=y' ~/kata-kernel/out/opt/kata/share/kata-containers/config-6.18.62-211
```

The last command prints `2`. If not, the two option files were not in
`tools/packaging/kernel/configs/fragments/common/` at the `setup` step of the
kernel build. Copy them and build again.

`kata-containers.img` is a guest image whose Kata agent has the two changes.

No release of Kata Containers has these changes.
[The Kata agent](../../../cluster-api-provider-podvm/node-image/README.md#the-kata-agent)
says what each change does. Until a release of Kata Containers has the
changes, the branch `integration/control-plane-kata-pods` of
`https://github.com/dims/kata-containers` is Kata Containers 4.4.0 with them.
Clone that branch as `KATA_SRC`:

```bash
export KATA_SRC="${HOME}/kata-containers"
git clone --branch integration/control-plane-kata-pods https://github.com/dims/kata-containers.git "${KATA_SRC}"
```

Build the image in that tree, with the make target of Kata. The build runs in
containers and needs Docker. `USE_CACHE=no` makes it use this tree and not a
published artifact.

```bash
USE_CACHE=no make -C "${KATA_SRC}/tools/packaging/kata-deploy/local-build" rootfs-image-tarball
mkdir -p /tmp/kata-out
tar --zstd -xf "${KATA_SRC}/tools/packaging/kata-deploy/local-build/build/kata-static-rootfs-image.tar.zst" -C /tmp/kata-out
cp -L /tmp/kata-out/opt/kata/share/kata-containers/kata-containers.img "${KATA_GUEST_DIR}/kata-containers.img"
```

`ls -lh "${KATA_GUEST_DIR}/kata-containers.img"` shows a file of about 100 MB.
The build downloads a Rust toolchain and packages. A failed download is the
usual cause of a fault.

On arm64 the host cluster needs one more build. Kata Containers 4.4.0 has
Cloud Hypervisor and a Rust runtime that drives it on arm64 too: its
kata-deploy image for arm64 holds both, and its installer knows the shim
`clh-runtime-rs` there. What it does not have is the configuration file
`configuration-clh-runtime-rs.toml`, which its release build makes for amd64
only, and its chart lists that shim for amd64 only. `kata-deploy-image.sh`
makes the file from the same tree, with the Makefile of the Rust runtime, and
builds `podvm-kata-deploy:4.4.0`: the kata-deploy image of Kata with that one
file more. It compiles nothing. From the repository root:

```bash
KATA_SRC="${KATA_SRC}" controller/hack/podvm-kind/kata-deploy-image.sh
```

On arm64 `docker image inspect podvm-kata-deploy:4.4.0 --format '{{.Architecture}}'`
then prints `arm64`. `up.sh` loads that image into the kind nodes, and
`kata-deploy-values-arm64.yaml` gives the chart its name and lets the shim
count for arm64. On amd64 the script does nothing, and the chart takes the
image of Kata. The script, the image and the lines of that values file that
name them can go when a Kata release has the configuration for arm64.

On arm64 the guest of the runtime class boots with ACPI, through two kernel
parameters in `kata-deploy-values-arm64.yaml`. With a device tree, the default
there, the guest gets no event for a block volume and does not give one back,
and a control plane node has two. A guest with ACPI has no RTC, so the node
image waits for a right clock before it starts the node, 6 s to 31 s in a new
guest.
[Kata on arm64](../../../cluster-api-provider-podvm/node-image/README.md#kata-on-arm64)
has the reasons, the numbers and what ran with ACPI. Each step of this page
ran with it.

Two things that a run on arm64 showed: a block volume is a virtio block disk
in the guest, as on amd64, and Cloud Hypervisor keeps the memory of a guest in
a memory file of its own process, so a kind node needs no larger `/dev/shm`.

## 2. Build the images and nvkectl

[The node image README](../../../cluster-api-provider-podvm/node-image/README.md#build)
builds the container node image of this repository, `cwe-capd-kindest-node:local`,
for the join token method. The node image of a control plane pod sits on it.
`cwe-capd-kindest-node:local` is also the image of a simulator worker. Then,
from the repository root:

```bash
BASE_IMAGE=cwe-capd-kindest-node:local IMAGE=podvm-node:local \
  cluster-api-provider-podvm/node-image/build-image.sh
make -C controller docker-build-local IMG=nvke-controller:local LOCAL_PLATFORM="linux/$(go env GOARCH)"
make -C cluster-api-provider-podvm docker-build PLATFORMS="linux/$(go env GOARCH)" BUILDX_OUTPUT=type=docker
docker build --tag docker.local/cwe-profiles:tilt controller/test/fixtures
make -C cli build
export PATH="${PWD}/cli/bin:${PATH}"
```

`go env GOARCH` is the architecture of the machine. A kind node runs only
images of that architecture, and `docker-build-local` builds for amd64 when
nothing names the platform.

`docker.local/cwe-profiles:tilt` is the image of the profiles fixture. The
deploy path names it, as the `capnico-e2e` path does, and an init container of
the NVKE controller copies the profiles out of it. The last two lines build
`nvkectl` and put it on the search path.

`docker image inspect podvm-node:local nvke-controller:local cluster-api-provider-podvm:latest docker.local/cwe-profiles:tilt --format '{{.RepoTags}}'`
prints four lines, and `nvkectl version` prints a version.

## 3. Bring the host cluster up

```bash
controller/hack/podvm-kind/up.sh
```

The script runs eight steps, which its header lists. It stops at the first
fault and names the step. Each step can run again alone, for example
`up.sh kata`. Then look at what the script made:

```bash
kubectl --context kind-podvm get nodes
kubectl --context kind-podvm get runtimeclass kata-podvm
kubectl --context kind-podvm -n podvm-clusters get network-attachment-definitions
kubectl --context kind-podvm -n metallb-system get pods
kubectl --context kind-podvm get pv
```

The commands show four nodes that are Ready, the runtime class, the attachment
`nodenet`, MetalLB pods that run, and twelve volumes with the status
`Available` and the class `podvm-block`, six of 20Gi and six of 8Gi. With
fewer than twelve volumes, read the logs of the pods in the namespace
`local-static-provisioner`. On arm64 the message
`no image podvm-kata-deploy:4.4.0` at the step `kata` means that
`kata-deploy-image.sh` did not run.

Check Kata with a plain pod on the runtime class, before any other step uses
it:

```bash
kubectl --context kind-podvm run kata-check --image=busybox:1.36 --restart=Never --overrides='{"spec":{"runtimeClassName":"kata-podvm"}}' -- sleep 3600
kubectl --context kind-podvm wait --for=condition=Ready pod/kata-check --timeout=120s
kubectl --context kind-podvm exec kata-check -- uname -r
kubectl --context kind-podvm delete pod kata-check
```

`uname -r` prints `6.18.62`, which is the guest kernel and not the kernel of
the machine. If not, `kubectl --context kind-podvm describe pod kata-check`
names the fault. A message about the kernel or the image file means that
section 1 did not give the file that `up.sh kata` copied. Without this check a
wrong file shows late, as a control plane pod that does not start.

Then load the four images into the kind nodes:

```bash
platform="linux/$(go env GOARCH)"
for image in podvm-node:local nvke-controller:local cluster-api-provider-podvm:latest docker.local/cwe-profiles:tilt; do
  for node in $(kind get nodes --name podvm); do
    docker save --platform "${platform}" "${image}" | docker exec -i "${node}" ctr -n k8s.io images import --digests -
  done
done
```

`kind load docker-image` can fail with the containerd image store of Docker,
when the store has one platform of an image. The loop works with both stores.

`docker exec podvm-worker crictl images | grep -c -E 'podvm-node|nvke-controller|cluster-api-provider-podvm|cwe-profiles'`
prints `4`.

## 4. Install Cluster API and the provider

From the repository root:

```bash
CAPI_VERSION="$(make --no-print-directory print-CAPI_VERSION)"
clusterctl init --kubeconfig-context kind-podvm --core "cluster-api:${CAPI_VERSION}" \
  --bootstrap "kubeadm:${CAPI_VERSION}" --control-plane "kubeadm:${CAPI_VERSION}" --wait-providers
kubectl --context kind-podvm apply -k cluster-api-provider-podvm/config/default
kubectl --context kind-podvm -n podvm-system rollout status deployment/podvm-controller-manager
```

## 5. Install CAPNICo and start the simulator

The example cluster of step 7 has one worker pool of the NICo simulator, so
CAPNICo and the simulator come first. CAPNICo is built from its source, at the
version that this repository pins.
[Get the CAPNICo source](../../../docs/get-started/quickstart-local.md#get-the-capnico-source)
says why the source is a writable copy of the Go module. From the repository
root:

```bash
kubectl config use-context kind-podvm
CAPNICO_MODULE_DIR="$(go mod download -json github.com/dsx-ai-factory/cluster-api-provider-nico | jq -r .Dir)"
export CAPNICO_SOURCE_DIR="${PWD}/controller/.local/capnico-source"
mkdir -p "${CAPNICO_SOURCE_DIR}"
cp -R "${CAPNICO_MODULE_DIR:?}/." "${CAPNICO_SOURCE_DIR}/"
chmod -R u+w "${CAPNICO_SOURCE_DIR}"
CAPNICO_STAGED_CHART_DIR="${PWD}/controller/.local/capnico-chart" KIND_CLUSTER_NAME=podvm \
  bash controller/hack/nico-provider/install-capnico.sh
controller/hack/podvm-kind/up.sh sim
```

`install-capnico.sh` and the script of the next step use the current context of
`kubectl`, which the first line sets.

`kubectl --context kind-podvm -n capnico-system get pods` shows a manager that
runs. `up.sh sim` waits for the answer of the simulator and ends with no
error. The log of the simulator is
`~/.local/state/podvm-kind/nico-sim/nico-sim.log`.

`up.sh sim` asks the simulator from the machine. CAPNICo asks it from a pod,
and a firewall of the machine can drop that path. `up.sh` has two more steps
for the simulator, and both end with no error when all is well:

```bash
controller/hack/podvm-kind/up.sh sim-probe
controller/hack/podvm-kind/up.sh sim-check
```

`sim-probe` asks the simulator from a pod of the host cluster. `sim-check`
ends with an error when the process of the simulator is gone or does not
answer. Nothing starts the simulator again, so run `sim-check` when a worker
does not come.

A worker is a privileged container on the kernel of the machine, on the node
network alone. The pod network of the tenant cluster needs the kernel module
`openvswitch` there, and `up.sh sim` loads it.

## 6. Install the management plane

`controller/hack/ci/deploy-stack.sh` installs a deploy path of
`controller/deploy/` with the values of one run. `up.sh env` prints those values
for this cluster.

```bash
eval "$(controller/hack/podvm-kind/up.sh env)"
controller/hack/ci/deploy-stack.sh nvke-controller:local
```

The path sets the controller for the provider: it accepts the `infra` object,
has the RBAC for the three kinds of the provider, gives a node its identity from
a join token, and asks the provider for a new pod when a node must reboot. The
NVKE controller refuses the reboot label on a control plane node, and each
node of the provider on this page is one. So here that request comes for no
node of the provider, and the label reboots a worker of the simulator.

```bash
helm --kube-context kind-podvm list --all-namespaces
kubectl --context kind-podvm -n nvke-controller get pods
kubectl --context kind-podvm get clusterrole nvke-controller-podvm
```

The list has the five releases of this step with the status `deployed`:
`postgresql`, `spire-crds`, `temporal`, `spire` and `nvke-controller`. It also
has the four releases of the steps before. The other two commands show a
controller pod that runs, and the ClusterRole. If a release is not there,
`deploy-stack.sh` printed the item that failed, and
`kubectl --context kind-podvm get pods --all-namespaces | grep -v -E 'Running|Completed'`
shows what does not start.

After this step `kubectl --context kind-podvm get pv` shows one more volume,
of the class `standard`. It is the volume of the SPIRE server.

The three Cluster API controllers and the provider read the kubeconfig Secret
of each new cluster. With `nvkeOIDCAuth` that kubeconfig has no client
certificate: its user is the SPIRE exec-auth plugin. One script gives the four
Deployments the plugin and the workload API of SPIRE. It takes the current
context of the kubeconfig, which section 5 set to `kind-podvm`:

```bash
controller/hack/apply-capi-spiffe-exec-auth.sh
```

It prints `patching` for the four Deployments, `skip` for the one of CAPD,
which is not here, and `successfully rolled out` for each of the four.

## 7. Create a cluster

```bash
API_PORT=8080
kubectl --context kind-podvm -n nvke-controller port-forward service/nvke-controller "${API_PORT}:8080" &
kubectl config view --raw --minify --context kind-podvm >podvm.kubeconfig
nvkectl config set-site --name podvm --url "http://localhost:${API_PORT}" --kubeconfig "${PWD}/podvm.kubeconfig"
nvkectl create cluster -f cli/examples/podvm-cluster.yaml
```

`API_PORT` is the local port of the port forward. Take another free port when
something on the machine already listens on 8080.

The request of the example has the field `controlPlaneEndpoint`, with the
address of the control plane Service.
[What this folder needs from NVKE](#what-this-folder-needs-from-nvke) says what
happens with an NVKE tree that does not have the field.

`nvkectl` gets its own token. A direct call of the API needs a token in its
`Authorization` header:

```bash
export API=http://localhost:${API_PORT}
TOKEN=$(kubectl --context kind-podvm -n nke-clients create token nke-client --audience https://nke.tilt.local)
curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $TOKEN" "$API/api/clusters"
```

The call prints `200`. A token lasts one hour, so make a new one when a call
answers `401`.
[Authenticating to the NVKE API](../../docs/authenticating-to-the-api.md) says
how the API checks a token.

`kubectl --context kind-podvm -n podvm-clusters get pods` shows one pod for each
control plane node. `nvkectl get clusters` shows the cluster as `Provisioned`
when the first control plane node is up. The other nodes join after that.
`nvkectl get kubeconfig podvm-example --output-file <file>` writes the
kubeconfig of the cluster, and `kubectl --kubeconfig <file> get nodes` shows
each node when it has joined.

[Scenarios on the kind host cluster](SCENARIOS.md) has ten scenarios for this
cluster, each with its commands and a pass rule. Its first scenario is the
create of this section, and its last one is the delete. Sections 8 and 9 below
are two of them in short.

## 8. Delete a control plane pod

The provider makes a lost pod again, with no request to NVKE:

```bash
kubectl --context kind-podvm -n podvm-clusters get pods -o wide
POD=$(kubectl --context kind-podvm -n podvm-clusters get pods -o name | head -n 1)
kubectl --context kind-podvm -n podvm-clusters delete $POD
kubectl --context kind-podvm -n podvm-clusters get pods -o wide --watch
```

The last command runs until Ctrl-C. A new pod comes with the same name, on the
same kind worker. Its node is Ready again in
`kubectl --kubeconfig <file> get nodes -o wide`, with the same name and the
same address.
[A lost pod and a reboot](../../../cluster-api-provider-podvm/README.md#a-lost-pod-and-a-reboot)
says what the provider does.

## 9. Add workers

`cli/examples/podvm-nico-mock-nodepool.yaml` is a request for one more pool of
workers of the simulator. The request needs the ID of the cluster:

```bash
ID=$(nvkectl get clusters podvm-example -o json | jq -r '.[0].id')
sed "s/^clusterID: .*/clusterID: $ID/" cli/examples/podvm-nico-mock-nodepool.yaml | nvkectl create nodepool -f -
nvkectl patch nodepool extra-workers --cluster podvm-example --patch 'desiredNodeCount: 2'
```

The new workers join and are Ready, and `docker ps` shows one container for
each worker. A worker of the simulator runs the Kubernetes version of its
image.

A lower count of a pool removes no node. Only a node delete does. The delete
needs the ID of the node, which the API lists:

```bash
curl -s -H "Authorization: Bearer $TOKEN" "$API/api/nodes?clusterName=podvm-example" \
  | jq -r '.nodes[] | [.id, .name, .ip, .controlPlane, .conditions.kubernetesReady.status] | @tsv'
curl -X DELETE -H "Authorization: Bearer $TOKEN" "$API/api/nodes/<ID of one worker>"
```

The `DELETE` call prints nothing, and NVKE answers 202. The worker leaves the
cluster, and its container is gone. NVKE makes a new worker, because the pool
still asks for its count.

A label on the Node is the reboot request of NVKE:

```bash
kubectl --kubeconfig <file> get node <name of a worker> -o jsonpath='{.status.nodeInfo.bootID}{"\n"}'
kubectl --kubeconfig <file> label node <name of that worker> nvke.nvidia.com/reboot=try-1
```

The Node is not Ready for a short time. Then it is Ready with another boot ID.

## Clean up

Delete each tenant cluster first, and look at what the delete leaves:

```bash
nvkectl delete cluster podvm-example
nvkectl get clusters
kubectl --context kind-podvm -n podvm-clusters get pods,pvc,service
kubectl --context kind-podvm -n nvke-system get podvmclusters,podvmmachines
kubectl --context kind-podvm get pv
docker ps --format '{{.Names}}'
```

If scenario 10 of the scenarios page ran before, the cluster is gone, and the
first command answers `not found`.

After one to two minutes no cluster, no pod, no claim, no Service and no
provider object is left. The twelve volumes of the class `podvm-block` have
the status `Available` again, with no step by hand. The list has 13 volumes
under one header line, because the volume of the class `standard` of the
SPIRE server stays. `docker ps` shows the four kind nodes, and the build
container of `buildx` if an image build made one.

Stop the port forward of step 7. It is a background job of the shell of that
step. There `jobs` shows its number, and `kill %<number>` stops it. From
another shell, `pkill -f 'port-forward service/nvke-controller'` stops it.
Then:

```bash
controller/hack/podvm-kind/down.sh
```

`down.sh` stops the simulator, deletes the kind cluster, detaches the loop
devices, deletes their files and removes the network `podvm-nodenet`. If a
worker container of the simulator is still there, because a cluster was not
deleted first, `down.sh` removes it before the network. These things stay on
the machine:

- The kernel modules `vhost_vsock`, `vhost_net` and `openvswitch`, and the
  inotify limit, until the next restart.
- The Docker network `kind`, and each image that you built or pulled.
- Image names that no command of this page has. `docker-build-local` also
  gives the controller image the names `$(IMG_NAME):<commit>` and
  `$(IMG_NAME):<version>`, with the `IMG_NAME` of `controller/Makefile`. The
  guest image build of Kata makes the images `build-kata-deploy`,
  `image-builder-osbuilder` and `ubuntu-rootfs-osbuilder`.
- The build cache of Docker, the build container of `buildx` with its volume,
  the cache of Helm, and the module cache and the build cache of Go.
- The folders `~/kata-kernel`, `~/.local/state/podvm-kind` and `/tmp/kata-out`.
  In the tree, the folder `controller/.local` and the file `podvm.kubeconfig`.
- The folder `~/kata-containers`, the Kata tree of section 1.
- The site `podvm` in the settings of `nvkectl`, and its token cache.
- The folder `~/podvm-try`, with the files of the scenarios.

## The run with no person

`controller/hack/ci/podvm-e2e.sh` runs sections 1 to 7 of this page and
scenarios 1, 2, 3, 8 and 10 of the scenarios page with no person. Then it runs
specs of [`controller/test/e2e`](../../test/e2e/README.md#the-podvm-backend),
the suite of the other E2E lanes, on the same host cluster, and then
`down.sh`. From the repository root:

```bash
make test-e2e-podvm-ci
```

The specs are those of the entry `podvm` of that suite and the three health
specs of the NVKE controller. The entry makes a cluster of its own with the
request of `cli/examples/podvm-cluster.yaml` and with etcd encryption, so
scenario 10 has deleted the cluster of the scenarios before. The shared specs
then check that cluster: each node is Ready, the CIS benchmark scan passes,
the trace of each node is in the audit log of its node agent, a worker pool
scales up and down, a worker reboots by the label, a pod of each node reaches
a pod of another node and a Service after each of those, the cluster is
deleted, and the Secret of tenant access is gone. The two OIDC specs of the
suite run too, because the deploy path turns OIDC on: the identities of NVKE
are authorized on the API server of the cluster, and the kubeconfig and trust
bundle Secrets are gone after the delete.
`NKE_E2E_LABEL_FILTER` picks other specs, `PODVM_E2E_SUITE=false` leaves the
specs out, and `PODVM_E2E_SCENARIOS=none` runs the specs alone.

One job of the lane took 47 minutes on its amd64 runner: 26 minutes for
sections 1 to 7, 9 for the five scenarios and 11 for the specs. One run on an
arm64 machine took 52 minutes: 27, 11 and 13. Each column below is that one
run, and another machine gives other times.

| Spec of the entry `podvm` | amd64 runner | arm64 machine |
|---|---|---|
| creates the cluster | 140 s | 165 s |
| brings every desired node to Ready | 80 s | 97 s |
| passes the CIS benchmark scan after creation | 39 s | 45 s |
| carries each ProvisionNode trace into the agent audit logs | 75 s | 100 s |
| scales the node pools up | 112 s | 140 s |
| passes the CIS benchmark scan with the node pools scaled up | 32 s | 44 s |
| scales the node pools back down | 43 s | 50 s |
| reboots a worker node via the label | 108 s | 112 s |
| deletes the cluster | 50 s | 50 s |
| All 16 specs, 13 of which run | 680 s | 803 s |

Each step has a time limit, and the exit code and the last line name a step
that fails. The first lines of the script have its settings and its exit
codes. The script puts what this page puts into the home directory and into
`/tmp` under `controller/.local`: the Kata trees, the guest files, the files
of `up.sh`, the kubeconfigs and the site of `nvkectl`. It builds the same
image names as this page. At its end it removes the host cluster, and a kind
cluster with the name `podvm` that was there before the run stops it at its
first step.

The lane `PodVM E2E` (`.github/workflows/podvm-e2e.yml`) runs that target on
amd64, in legs. A leg is one run of the script on a runner of its own, with
its own scenarios and its own label filter. The script names both for each
leg, and `PODVM_E2E_LEG` says which leg a run is. A run with no leg named is
the leg `scenarios`, which is the run that this section describes. This is the
run of the leg `pools`:

```bash
PODVM_E2E_LEG=pools make test-e2e-podvm-ci
```

| Leg | What it runs after sections 1 to 6 |
|---|---|
| `scenarios` | Scenarios 1, 2, 3, 8 and 10, and then the entry `podvm` of the suite |
| `pools` | The entries `podvm node pools` and `podvm multi pod CIDRs`, and the authentication specs of the NVKE API |
| `upgrade` | The entry `podvm k8s upgrade`. The leg builds the node image of Kubernetes 1.37.0 and loads it into the kind nodes |
| `controller` | The entries `podvm via nvkectl` and `podvm control-plane controller` |
| `encryption` | The entries `podvm with etcd encryption` and `podvm brownfield OIDC enablement` |

Each leg also runs the three health specs of the NVKE controller.
[The podvm backend](../../test/e2e/README.md#the-podvm-backend) says what each
entry checks, and what the entries of the other backends check and this one
does not run. A leg with two entries ends its specs at the first failure,
because the second cluster needs the address of the first.

The lane starts on a pull request that changes this folder, the script, or
the requests and the spec files of the backend in the suite, on a nightly
schedule and by hand, and it is advisory: no merge waits for it. On a pull
request it runs the leg `scenarios` alone, because each leg holds a runner
with KVM for most of an hour. The schedule runs all five legs. A run by hand
runs all five too, or the one leg that its input `leg` names.

## Known obstacles

- **A firewall that drops forwarded packets of a Docker bridge.** Then no
  container reaches the internet. A kind node cannot install D-Bus or pull an
  image, a node of the tenant cluster cannot pull, and the build containers of
  Kata cannot download. This page has no way around it.
- **A name server that a container cannot reach.** Docker gives a container
  the name servers of the machine. If the name server of the machine answers
  on one interface only, the check of the machine fails with `bad address`.
  Give the Docker daemon a name server that a container reaches, with its
  `dns` setting.
- **A Docker with no `buildx`.** The build of the controller image and of the
  provider image needs it. Install the `buildx` plugin of Docker. On Ubuntu
  24.04 it is the package `docker-buildx`.
- **A proxy.** Docker, the kind nodes and the nodes of the tenant cluster each
  need the proxy settings. This page does not set them.
- **`kind load docker-image` fails in section 5.** `install-capnico.sh` uses
  `kind load` for the CAPNICo image, and section 3 says when that command
  fails. The script then prints `kind load failed` and loads the image
  `cluster-api-provider-nico:local` into each kind node by itself, in the way
  of the loop of section 3. No step by hand is necessary.
- **The subnet `172.28.0.0/16` is in use.** `up.sh network` then fails. The
  subnet is a constant of `up.sh`, of `metallb.yaml` and of the example
  request.
- **On arm64, the first start of a container after its end can fail.** After
  a container ends, the guest needs a moment to give its block volumes back. A
  start of the container in that moment fails with
  `The file is already locked`. The kubelet starts the container again, and
  that start passes. In five starts of a control plane node in the same pod,
  one failed so and passed 13 s later. In one more start, in another run, the
  first try passed, and the node was Ready 117 s after a reboot in the node.
  No step of this page starts a container again in place. NVKE and the
  provider make a new pod.
- **Each volume is on the one disk of the machine.** A volume of this host
  cluster is a loop device over a file, and each file is on one disk. In
  three of four runs on amd64 calls of the API of the cluster failed during
  an upgrade of the Kubernetes version: two calls in each of two runs, and
  one call in one run. In the two runs with two calls the etcd member of a
  node that served the API was slow for about 12 s to 15 s, and the
  provisioner cleaned the volumes of a deleted node on the same kind worker
  at that time. The times fit. In the second of these runs that member wrote
  `slow fdatasync`, with 2.2 s for one sync. In the run with one call one
  etcd member logged `apply request took too long` at that time. No log line
  proves that the clean is the cause. No run on arm64 had a failed call
  during the upgrade.

## What is not covered

- A restart of the machine or of a kind node. The bridge, the loop devices and
  their device nodes are gone then. Run `up.sh` again.
- More than one machine, and any real storage or network.
- Scenarios 4 to 7 and 9 in a workflow, and any workflow on arm64. The lane
  of [The run with no person](#the-run-with-no-person) runs the other five
  scenarios, on amd64.
