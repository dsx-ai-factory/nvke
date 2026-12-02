# Node image for pod machines

This folder builds the image that the pods of `cluster-api-provider-podvm` run.
The image is the container node image of this repository
(`controller/hack/capd-kindest-node`) plus the files below. In the pod it runs
systemd, containerd, the kubelet, the SPIRE agent and the NVKE node agent, so
the NVKE controller drives the node as it drives a machine.

The Kubernetes version, the node agent and the CNI packages come from the base
image. Build one image for each Kubernetes version.
[A second Kubernetes version](#a-second-kubernetes-version) has the commands.

## Build

### The base image

A pod has no TPM, so the node gets its SPIRE identity from a join token. Build
the base image for that method, and give the NVKE controller the same method:
the chart value `nodeAgent.spireAttestationMethod: joinToken`, which needs
`spiffe.enabled: true`. [Pod VM](../../docs/site-bootstrap/infrastructure-providers.md#pod-vm)
has the other chart values.

The backend E2E of the repository builds the base image with two commands
(`controller/hack/ci/backend-e2e.sh`). These are the two commands, with each
input that this image needs:

```bash
cd controller
bundles="$PWD/.local/podvm-bundles"
arch="$(go env GOARCH)"

# The SPIRE agent bundle and the OVN-Kubernetes packages, from public sources,
# for the architecture of the machine.
CNI_PLUGIN=ovn-kubernetes BUNDLE_ARCH="$arch" bash hack/ci/prepare-capd-bundles.sh "$bundles"

# CAPD_SPIRE_ATTESTATION_METHOD   join token in place of the default, tpm
# CAPD_NODE_AGENT_LOCAL_BUILD     the node agent of this tree, from agent/
# SPIRE_AGENT_BUNDLE_PATH         the SPIRE agent of the first command
# CAPD_CNI_*_DEB_PATH, CAPD_HELM_DEB_PATH
#                                 the charts and images of OVN-Kubernetes, and
#                                 Helm: the node installs its CNI from them
# CAPD_KINDEST_NODE_IMAGE         the name of the base image
CAPD_SPIRE_ATTESTATION_METHOD=joinToken \
CAPD_NODE_AGENT_LOCAL_BUILD=true \
SPIRE_AGENT_BUNDLE_PATH="$bundles/spire-agent.tgz" \
CAPD_CNI_CHARTS_DEB_PATH="$bundles/nvke-cni-ovn-charts-2.4.2_2.4.2_${arch}.deb" \
CAPD_CNI_IMAGES_DEB_PATH="$bundles/nvke-cni-ovn-images-2.4.2_2.4.2_${arch}.deb" \
CAPD_HELM_DEB_PATH="$bundles/nke-e2e-helm.deb" \
CAPD_KINDEST_NODE_IMAGE=cwe-capd-kindest-node:local \
  bash hack/capd-kindest-node/build-image.sh
```

Use these two commands: CI runs them. The package names carry the
OVN-Kubernetes version, so take them from that script when they change.
`make -C controller capd-image CAPD_SPIRE_ATTESTATION_METHOD=joinToken` is a
shorter form for a developer machine. The target does not name the variable.
`make` gives it to `build-image.sh` through the environment, from the command
line or from the environment of `make`.

One input is not on the command lines: the version of the node agent.
`build-image.sh` takes it from `git describe --tags --always --dirty --match 'v*'`
of the tree. A clone with no version tag gives a bare commit ID there. The NVKE
controller reads the agent version before some changes, and it refuses a
version that it cannot read: the change that turns etcd encryption on needs
0.1.26 or newer. So the clone needs its version tags and the commits back to
the newest one, which a shallow clone does not have. Fetch the tags before the
build, and check the version in the image after it:

```bash
git fetch --tags
docker run --rm --entrypoint /usr/local/bin/nvke-agent cwe-capd-kindest-node:local --version
```

A good version starts with `v` and a release number. A bare commit ID does not.

### This image

The base image must be in the local image store.

```bash
BASE_IMAGE=cwe-capd-kindest-node:local IMAGE=registry.example.com/nvke/podvm-node:1.36.4 \
  cluster-api-provider-podvm/node-image/build-image.sh
```

The script compiles `podvm-bootstrap` and `wait-for-clock` with the Go
toolchain of the host and runs one `docker build` with no network. Push the
image to a registry of the host cluster, and name it in
`spec.template.spec.image` of the `PodVMMachineTemplate`.

### A second Kubernetes version

A node runs only the Kubernetes version of its image. So an upgrade of a
cluster needs a second pair of images first, a base image for the new version
and this image on top of it. `CAPD_KINDEST_NODE_TAG` names the tag of the image
`kindest/node` that the base image starts from. Its default is `v1.36.4`, in
`build-image.sh` of the base image.

Run the second command of [the base image](#the-base-image) again with that
variable and with another name for the base image. Then build this image on
the new base image:

```bash
cd controller
bundles="$PWD/.local/podvm-bundles"
arch="$(go env GOARCH)"

CAPD_KINDEST_NODE_TAG=v1.37.0 \
CAPD_KINDEST_NODE_IMAGE=cwe-capd-kindest-node:v1.37.0 \
CAPD_SPIRE_ATTESTATION_METHOD=joinToken \
CAPD_NODE_AGENT_LOCAL_BUILD=true \
SPIRE_AGENT_BUNDLE_PATH="$bundles/spire-agent.tgz" \
CAPD_CNI_CHARTS_DEB_PATH="$bundles/nvke-cni-ovn-charts-2.4.2_2.4.2_${arch}.deb" \
CAPD_CNI_IMAGES_DEB_PATH="$bundles/nvke-cni-ovn-images-2.4.2_2.4.2_${arch}.deb" \
CAPD_HELM_DEB_PATH="$bundles/nke-e2e-helm.deb" \
  bash hack/capd-kindest-node/build-image.sh

cd ..
BASE_IMAGE=cwe-capd-kindest-node:v1.37.0 IMAGE=registry.example.com/nvke/podvm-node:1.37.0 \
  cluster-api-provider-podvm/node-image/build-image.sh
```

The first command of that section does not run again, because its files are
still in `controller/.local/podvm-bundles`. The two commands above ran for
`v1.37.0` on amd64 and on arm64. The make target `capd-image` gives both
variables to the script too, as in
`make -C controller capd-image CAPD_KINDEST_NODE_TAG=v1.37.0 CAPD_KINDEST_NODE_IMAGE=cwe-capd-kindest-node:v1.37.0`.
That form is from the Makefile, not tested.

## What the image adds to the base image

| File | Difference from the base image | Kind |
|---|---|---|
| `podvm-entrypoint` | The entry point. It mounts the two volumes, keeps node state on the `/var` volume, sets the kernel values that a node needs, checks the hostname, waits for a right clock, and starts the entry point of the base image | Contract |
| `format-if-empty` | It makes ext4 on a volume device, and only when the device proves to be empty | Contract |
| `clock/` | The program `wait-for-clock`. It waits until the clock is synchronized, on a machine whose kernel has no start value for its clock | For a guest on arm64 that boots with ACPI |
| `bootstrap/`, `units/podvm-bootstrap*.service` | The program `podvm-bootstrap` and its two units apply the bootstrap data | Contract |
| `podvm-endpoint-ready` | The program of the readiness probe | Contract |
| `units/zz-podvm-agent-flags.conf` | The flags of the node agent: no mlx5 rescan, and three flags of the control plane endpoint gate | Contract |
| `Dockerfile` | `/etc/default/nvke-agent` is a link into the `/var` volume, so the agent settings stay through a new pod | Contract |
| `Dockerfile` | `/var/lib/dbus/machine-id` is a link to `/etc/machine-id` | Correction of the base image |
| `ovs-datapath-check`, `units/zz-podvm-builtin-datapath.conf` | The start step of Open vSwitch accepts a datapath that is built into the kernel | Correction of the base image |
| `build-ctr`, `Dockerfile` | The CNI image package of the base image is installed at build time | Correction of the base image |

`build-image.sh` builds the image, and `kernel/` holds the guest kernel options.

The right place for the three corrections is the base image:

- Each node of the base image has the same machine ID, because the image
  carries a D-Bus machine ID file and systemd takes it first.
- The start step of the base image loads the Open vSwitch module when
  `/sys/module/openvswitch` is absent. A kernel with the datapath built in has
  no such folder and no module, so the step fails there.
- A base image with a CNI image package installs it at each start of a node,
  before both agents. That delays each start, also the start of a new pod for a
  lost one. This image installs the package one time, at build. The package
  keeps its archive and the containerd store has the images, so the image grows
  by about two times the size of the archive.

## The contract with the provider

The provider side is in [the provider README](../README.md#the-pod).

| Point of the pod | What the image does |
|---|---|
| No command and no arguments | The entry point runs as PID 1 and ends in systemd |
| `/dev/podvm-var`, `/dev/podvm-etcd` | It makes ext4 on a device with no filesystem. It mounts the first at `/var`, with the `/var` content of the image at the first use, and the second at `/var/lib/etcd`. When it cannot tell if a device is empty, it formats nothing and the start stops |
| `/etc/podvm/bootstrap/value` | The cloud-config text of the NVKE controller. The image applies it one time for each Machine: the files before the SPIRE agent and the node agent start, the commands when the system is up. Then `cloud-init status` answers `done`, or `error` when a step fails |
| `PODVM_MACHINE_NAME` | The entry point stops with an error when the variable is absent or the hostname is another name |
| `PODVM_NODE_ADDRESS`, `PODVM_NODE_INTERFACE` | The CNI of the host cluster sets the address. The entry point only writes a warning when the address is not on the interface |
| Startup probe on port 15005 | The node agent listens there, on its secure port |
| Readiness probe `/usr/local/bin/podvm-endpoint-ready` | It passes when the gate file `/var/lib/nvke/control-plane-endpoint.gate` does not exist and `/readyz` of the local API server answers within 2 s with a status code below 400 |
| A new pod for the same Machine | `/var` and `/var/lib/etcd` are the volumes. The image also keeps `/etc/kubernetes`, `/etc/spire-agent`, `/kind`, the agent settings and one machine UUID on the `/var` volume |

How the bootstrap data is applied:

- A file takes a quoted octal mode or a bare number, as in cloud-init, up to
  `0777`.
- A new pod for the same Machine is a new container, so each path outside the
  `/var` volume has the content of the image again. The image writes each such
  file of the bootstrap data again. A file on the volume stays as it is.
- No command runs a second time for a Machine. The commands stop at the first
  one that fails, where cloud-init goes on with the next one.

## How to read a start

The entry point writes to the log of the pod. Its own lines have the prefix
`podvm-entrypoint:`, and the lines of a helper have the name of the helper. In
five cases it stops the container with an error line, before systemd starts:

| Error line | Cause |
|---|---|
| `the hostname ... is not PODVM_MACHINE_NAME` | The pod has no such variable, or its hostname is another name |
| `... is not a block device` | The pod does not give `/dev/podvm-var` or `/dev/podvm-etcd` as a block device |
| `format-if-empty: ... is not formatted` | The image cannot tell if the device is empty, so it formats nothing |
| `the cgroup namespace is still not private` | The entry point did not get a cgroup namespace of its own |
| `wait-for-clock: the kernel has no start value for its clock and the clock is not synchronized, the node does not start` | The kernel had no start value for its clock, and the clock was not synchronized after 60 s. [Kata on arm64](#kata-on-arm64) says which machine that is |

A start with no fault has one line of the entry point, from `wait-for-clock`,
its last step before systemd. The line has one of two forms, after a date and
a level:

```text
wait-for-clock: the kernel has a start value for its clock, no wait
wait-for-clock: the kernel has no start value for its clock, waited for a synchronized clock waited=<time> clockBefore=<time> clock=<time>
```

`waited` is the time of the wait, `clockBefore` the clock at its start and
`clock` the clock at its end.

The bootstrap program writes to the journal of the node, in the unit
`podvm-bootstrap.service` for the files and in the unit
`podvm-bootstrap-final.service` for the commands. It keeps its state in three
files on the `/var` volume. The first two are the markers, in the marker
folder `/var/lib/podvm/bootstrap`:

| File | Content |
|---|---|
| `/var/lib/podvm/bootstrap/machine` | The name of the Machine. The program writes it after the files of the first start |
| `/var/lib/podvm/bootstrap/commands` | `started` from the first command on, and `done` after the last command |
| `/var/lib/nico-containers/cloud-init/status` | `running`, `done` or `error`. `cloud-init status` prints this text |

The files phase logs one line at each start:

```text
wrote the bootstrap files machine=<name> firstStart=<true or false> files=<number> written=<number>
```

`firstStart=true` is the first start for the Machine, and the program then
writes each file. At a later start it writes only the files that are not on
the `/var` volume. In the test runs a new pod on the volumes of its Machine
logged `firstStart=false files=3 written=0`, with the bootstrap data of the
NVKE controller.

A phase that fails logs `bootstrap failed` with the cause and sets the status
`error`, and its unit fails. What a later start does then:

- A first start whose files phase failed runs again as a first start.
- The commands do not run again. After a command that failed, the marker
  `commands` stays `started`. Each later start then logs
  `no command runs again` and sets the status `error`. The image has no way
  back from that state. Replace the Machine, because a new Machine has new
  volumes. The unit tests of `podvm-bootstrap` have this case.
- A pod that stops while the commands run leaves the same marker, so each
  later start ends in the same way. This case is from the code, not tested.
- A command has no time limit. While a command hangs, the status stays
  `running`. This is from the code too, not tested.

## The flags of the node agent

The bootstrap data replaces the agent arguments of the base image. So the
drop-in `units/zz-podvm-agent-flags.conf` gives the node agent the flags of
this image.

### No mlx5 rescan

`--disable-mlx5-rescan` turns the rescan of the node agent off. At its start
the agent can remove the PCI devices of a DPU and scan the bus again. It does
that only on a machine with no network interface but loopback, whose DPU was
not up in time. A pod has its interfaces from the CNI before the agent starts,
and it has no PCI device of a DPU, so a node in a pod never needs the rescan.
Without the flag the agent tries it two times at each start and logs errors,
because `/sys` is read only in the pod.

### The control plane endpoint gate

The Service of the shared control plane endpoint sends traffic to each ready
pod. Before an operation that stops the API server or etcd of a node, the node
agent takes the node out of that Service. The drop-in sets three flags of the
node agent for that:

| Flag | Value | Why |
|---|---|---|
| `--control-plane-endpoint-gate-file` | `/var/lib/nvke/control-plane-endpoint.gate` | The agent makes this file, and the readiness probe fails while it exists |
| `--control-plane-endpoint-backend-interface` | `eth0` | The connections of the Service arrive on the pod network interface. The agent closes them and checks that no new one arrives |
| `--control-plane-endpoint-gate-settle` | `15s` | The agent waits this time before it closes the connections. The readiness probe of the provider needs up to 9 s to take a pod out, and the Service then drops the endpoint. 15 s leaves room for both |

The three flags do nothing with a node agent that has no control plane endpoint
gate. Such an agent does not know them, and an agent stops at a flag that it
does not know. So the build takes the three flags out of the drop-in when the
node agent of the base image does not know them, and prints a notice. The image
then has no gate: the readiness probe follows `/readyz` only, and a node leaves
the Service when its API server stops and not before.

A pod can run and have a `/readyz` that passes, and still not be ready. Then
look for the gate file in the pod, for example with
`kubectl exec <pod> -- cat /var/lib/nvke/control-plane-endpoint.gate`. A closed
gate keeps the pod out of the Service until its owner opens it. The owner is a
caller of the node agent or the node agent itself, and the text in the file
says which. The file is on the `/var` volume, so a new pod for the same Machine
starts with the gate closed too. That last point is from the code, not tested.

## What the host cluster and Kata must give

The image is tested with Kata Containers 4.4.0, its Rust runtime and Cloud
Hypervisor (the configuration `clh-runtime-rs`), on amd64 and on arm64. The
names below are those of that release. The provider README lists the other
needs of the host cluster.

### The guest kernel

The guest kernel configuration of that release has no Open vSwitch and no
socket diagnostics. `kernel/ovs.conf` has 8 options for the Open vSwitch
datapath with Geneve, which OVN-Kubernetes needs on a node. `kernel/sockdiag.conf`
has 3 options for `ss -K`, which the node agent uses to close the connections of
a node: without them `ss -K` ends with exit code 0 and closes nothing.

The build host needs a C compiler, `make`, `patch`, `flex`, `bison`, `yq` and
the headers of `libelf`. `tools/packaging/static-build/kernel/Dockerfile` of
Kata has the full package list.

On Ubuntu 24.04 the packages `flex`, `bison` and `libelf-dev` give three of
these tools, and the packages `docker.io` and `docker-buildx` give the Docker
of the image builds. Two tools do not come from a package of that system:

- **Go.** The image builds compile the node agent and `podvm-bootstrap` on the
  host. This repository asks for Go 1.27.4 (`go.work`), and the Go package of
  Ubuntu 24.04 has version 1.22. Take Go from go.dev and put it on the search
  path.
- **`yq`.** The package `yq` of Ubuntu 24.04 is another program than the one
  that the kernel build of Kata calls. Kata installs the `yq` of
  `github.com/mikefarah/yq` with its script `ci/install_yq.sh`, into
  `$GOPATH/bin`, which is `~/go/bin` by default. Put that folder on the
  search path.

One run on Ubuntu 24.04 on arm64 did the three builds of this page with these
five packages, Go 1.27.4 and `yq` v4.54.3. That machine had `git`, `make`,
`patch`, `curl` and a C compiler before the run.

Build the kernel with the two files. Start in the root of this repository:

```bash
nvke="$PWD"
mkdir -p ~/kata-kernel && cd ~/kata-kernel
git clone --depth 1 --branch 4.4.0 https://github.com/kata-containers/kata-containers.git
cp "$nvke"/cluster-api-provider-podvm/node-image/kernel/*.conf \
  kata-containers/tools/packaging/kernel/configs/fragments/common/
build() {
  kata-containers/tools/packaging/kernel/build-kernel.sh -a "$(uname -m)" -v v6.18.62 -f \
    -u https://cdn.kernel.org/pub/linux/kernel/v6.x/ -x -m "$@"
}
build setup
build build
DESTDIR="$PWD/out" PREFIX=/opt/kata build install
```

The version, the URL and the options `-x -m` are those of the release kernel,
for x86_64 and for aarch64, so the kernel differs from the stock kernel only by
the two files. `-a` names the architecture of the machine. The build is tested
on x86_64 and on aarch64. The result is
`out/opt/kata/share/kata-containers/vmlinux-6.18.62-211`.

### The Kata handler and the RuntimeClass

Copy the kernel file to each host node. The Kata installer does not bring it.
Then a Kata handler must name the kernel, the guest image and the block device
setting, and a RuntimeClass must name the handler. With the chart `kata-deploy`
that is one custom runtime in the chart values (`docs/helm-configuration.md` of
Kata, "Custom Runtimes"):

```yaml
customRuntimes:
  enabled: true
  runtimes:
    podvm:
      baseConfig: clh-runtime-rs
      dropIn: |
        [hypervisor.clh]
        kernel = "/opt/kata/share/kata-containers/vmlinux-podvm"
        image = "/opt/kata/share/kata-containers/kata-containers-podvm.img"
        block_device_cache_direct = true
      runtimeClass: |
        kind: RuntimeClass
        apiVersion: node.k8s.io/v1
        metadata:
          name: kata-podvm
        handler: kata-podvm
        overhead:
          podFixed:
            memory: "512Mi"
```

`spec.runtimeClassName` of the `PodVMCluster` is then `kata-podvm`. The two
file paths are examples. A custom runtime of this form is tested on amd64, and
on arm64 with one line more in its drop-in, which
[Kata on arm64](#kata-on-arm64) has. The reasons for the settings:

- **`overhead`.** The hypervisor runs in the cgroup of the pod, and its own
  memory counts there. The chart default for this runtime is 130Mi. With too
  little overhead the cgroup kills the hypervisor when the guest uses all of
  its memory. In a test with a memory limit of 8Gi the guest filled its memory
  by reading. The cgroup killed the hypervisor with 130Mi, and the hypervisor
  ran on with 192Mi and with 256Mi. A rule from that test is 100Mi plus 2
  percent of the memory limit, so 512Mi covers a limit up to about 20Gi. The
  largest limit of the test was 12Gi, and most cases ran one time.
- **`block_device_cache_direct`.** Without it the hypervisor writes a block
  volume through the page cache of the host, and those pages count in the
  cgroup of the pod. A write burst in the guest can then get the hypervisor
  killed. In a test with a memory limit of 8Gi and 512Mi of overhead the guest
  wrote 3 GiB to a block volume after it filled its memory by reading. Without
  the setting the cgroup killed the hypervisor in 3 of 3 runs. With the
  setting the hypervisor ran on in 3 of 3 runs. More overhead did not help
  without the setting, because the same write got the hypervisor killed with
  2Gi of overhead too. The setting costs a little sync time. In a fio test
  with the write pattern of etcd one `fdatasync` took 2.88 ms on average with
  the setting and 2.71 ms without it.
- **`baseConfig`.** The base configuration is the one of the Rust runtime,
  because the Go runtime of that release runs the hypervisor outside the
  cgroup of the pod. No memory limit holds the hypervisor then, and the kubelet
  does not count the memory of the guest for the pod. In a test the cgroup of
  such a pod showed no memory use. The Go runtime also needs one more setting
  for direct I/O, `block_device_cache_set = true`. That setting is from the
  code of that release, not tested.
- **`image`.** The guest image must have a Kata agent with the two changes
  below.

The tests behind these numbers ran on one amd64 machine with that release and
Cloud Hypervisor, and with the Rust runtime but for the test of the Go runtime.
The host cluster had one node, and each block volume was a loop device over a
file.

### Kata on arm64

On arm64 that release has Cloud Hypervisor and a Rust runtime that drives it,
but not the whole path. Its kata-deploy image for arm64 holds both programs,
and its installer knows the shim `clh-runtime-rs` there. The image has no
`configuration-clh-runtime-rs.toml`, because the release build makes that file
for amd64 only, and the chart lists the shim for amd64 only. So a host cluster
on arm64 needs a kata-deploy image with that file, and `arm64` in
`shims.clh-runtime-rs.supportedArches` of the chart values. The Makefile of the
Rust runtime makes the file when `CLHCMD=cloud-hypervisor` is on its command
line, and no value in the file depends on the architecture.

The guest must boot with ACPI there. Kata gives a block volume to a guest as a
disk that comes after the boot, and takes the disk away when the container
ends. Cloud Hypervisor tells a guest about both through ACPI only, and a guest
on arm64 boots with a device tree by default. With a device tree the guest
gets no event for such a disk. A pod with a block volume then does not start,
and the guest does not give a disk back, so a container with a block volume
does not start again in the same pod. A node has two block volumes. Two kernel
parameters turn ACPI on. They are one line more in the drop-in of the handler:

```toml
kernel_params = "cgroup_no_v1=all systemd.unified_cgroup_hierarchy=1 acpi=on acpi=nospcr"
```

- `acpi=on` makes the kernel take the ACPI tables and not the device tree.
- `acpi=nospcr` keeps the kernel from the serial console that the ACPI tables
  name. Kata gives the guest no serial console, and without the parameter no
  guest starts.
- The first two parameters are the value that the configuration of that
  release has for `kernel_params`. A value in the drop-in takes the place of
  that value, so the line names them again.

ACPI has a cost. A guest with ACPI has no RTC there. Its clock starts months
in the past, and the time service of the guest sets it some seconds after the
boot. The container of a node starts before that. A node with a clock in the
past refuses each certificate that is not valid yet for it, and it gives its
own certificates a wrong date. So the entry point of this image waits for a
right clock before it starts systemd. Its program `wait-for-clock` does not
wait where the kernel has a start value for its clock. That is each machine
on amd64, because the kernel reads the clock of the platform at its boot
there, with or without an RTC device, and a machine on arm64 with an RTC
device. A Kata guest on amd64 has no RTC device, its clock is right from the
boot, and no time service ever marks that clock as synchronized, so a wait
there would never end. With no start value the program waits until the kernel
says that the clock is synchronized. After 60 s with no synchronized clock the
entry point stops, and the node does not start with a wrong clock. In the test
below no node reached that limit.

One limit stays. After a container ends, the guest needs a moment to give its
disks back. A start of the container in that moment fails with
`The file is already locked`, and the kubelet starts the container again.

The numbers are from one test on arm64, with one cluster of three control
plane nodes and one worker:

- The three nodes waited 6.3 s, 6.8 s and 28.6 s for the clock, and a new pod
  for a lost one waited 31.1 s. A container that started again in the same
  guest did not wait.
- The container of a node ended and started again in the same pod five times,
  on three nodes. Each time the guest and both volumes were the same, and the
  node was Ready again. Four came back at the first try. One try came 68 ms
  after the end of the container, failed with the error above, and the next
  try passed 13 s later. The two other first tries that the kubelet made with
  no wait of its own came 367 ms and 772 ms after the end, and passed.
- The create and the delete of the cluster passed, and a new pod for a lost
  one.

More ran with ACPI on arm64, in one run on one machine: the builds of this
page, a host cluster, and one cluster through its create, a new pod for a
lost one, the replace of a node, a rollout to a new image, etcd encryption,
an upgrade of the Kubernetes version, workers and its delete. In that run one
control plane node started again in its pod after a reboot in the node. The
pod was the same, the first start of the container passed, and the node was
Ready 117 s after the reboot. One more run did each of these in one pass,
with a rollout with a full failure domain before the delete.

The image ran on arm64 with QEMU too, which that release has complete there.
The base configuration is then `qemu-runtime-rs`, and the section of the
drop-in is `[hypervisor.qemu]`, with the same three settings.

### The Kata agent

The node runs systemd in the container. The Kata agent of the guest image needs
two changes for that. Neither is in a release of Kata Containers.

- **Kill.** systemd moves each process of the container into a child cgroup.
  The agent looks for the processes of a container only in the cgroup of the
  container itself, so a kill reaches none of them. Without the change a stop
  of the container and a delete of the pod do not end the node until the
  runtime gives up, and a node that hangs cannot be killed. Kata Containers
  issue 14062 describes it.
- **Exec.** The agent puts the process of an exec into the cgroup of the
  container. After systemd starts, that cgroup has child cgroups with
  controllers, and the kernel refuses a process there with `EBUSY`. Without the
  change `kubectl exec` fails. The readiness probe of the provider is an exec
  probe, so no control plane pod gets ready. The change is Kata Containers pull
  request 13627 with one difference, an absolute path of the child cgroup in
  the call to systemd. It is not the pull request as it stands.

That makes two changes of the agent, kill and exec, and each is one commit. A
guest on arm64 needs no change of the agent more. It finds a block volume
because it boots with ACPI, see [Kata on arm64](#kata-on-arm64).

No release of Kata Containers has these changes. Until a release of Kata
Containers has the changes, the branch `integration/control-plane-kata-pods`
of `https://github.com/dims/kata-containers` is Kata Containers 4.4.0 with
them. The fork is only a place for the changes until then. The commit
`264bac84b` of that branch has the two changes of the agent and one change
of the Kata build for arm64.

| Change | Commit |
|---|---|
| Kill | `e0f559713` |
| Exec | `96a8d905b` |
| The build change for arm64 | `a9fb5d8e0` and `264bac84b` |

The exec commit is a backport of the first two commits of Kata Containers
pull request 13627 to Kata Containers 4.4.0, with the difference that the exec
point above names.

The build change is not a change of the agent. With it the build of the Rust
runtime makes `configuration-clh-runtime-rs.toml` for arm64, and the chart
`kata-deploy` lists the shim `clh-runtime-rs` for arm64.
[Kata on arm64](#kata-on-arm64) says why a host cluster on arm64 needs both.

## What is not covered

- No check of the merge gate runs the image in a pod. Its checks are the unit
  tests of `podvm-bootstrap` and of `wait-for-clock`, and the test of
  `format-if-empty`. One advisory lane runs the image in a pod, on amd64 only:
  `PodVM E2E` builds it and runs it as the three control plane nodes of a
  cluster on the kind host cluster, first for the scenarios and then for
  specs of the shared E2E suite.
  [The run with no person](../../controller/hack/podvm-kind/README.md#the-run-with-no-person)
  says what that lane runs.
- No workflow publishes the image. The lane builds it for its own run and
  keeps nothing.
- The image carries no kernel config file. The kubeadm wrapper of the base
  image ignores the `SystemVerification` check, which reads that file.
- The image adds no container image to those of the base image. A node pulls
  the pause image and the images of the cluster add-ons, so it needs a registry
  that it can reach.
- A new pod gives the node a new Open vSwitch system ID, because that file is
  not on the volume. OVN then sees a new chassis, and the old chassis row stays
  until OVN removes it.
- The journal is in memory. A new pod has no earlier log lines, also not the
  output of a bootstrap command.
- The join token of a node works one time. A node that is down for longer than
  the life of its SPIRE identity cannot get a new identity.
- The entry point needs both volume devices, also for a worker.
- A worker on real hardware has a risk from the OVN gateway settings. One
  node installs the OVN chart for the cluster, so each node gets the same
  gateway settings. A node of this image keeps `NKE_OVS_DATAPATH_TYPE=system`
  of the base image. Its node agent then installs OVN with the values of a
  container node: the gateway interface `br-ex` with no uplink, the local
  gateway mode, and no pod host port. A machine with the reference image has no
  bridge `br-ex`, because its node agent names the bridge after the interface
  of the default route. So OVN can fail on such a worker when the control plane
  runs in pods. This is from the code, not tested.
- Not tested: IPv6, a hypervisor other than Cloud Hypervisor and QEMU, and a
  runtime that is not Kata.
