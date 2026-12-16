# Create a workload cluster on Google Cloud with Cilium

Use the NVKE API on the [management VM](capg-install.md) to create one control-plane node and two workers. Cluster API Provider GCP (CAPG) creates the Google Cloud resources. You install Cilium to connect the pods.

**Expect two different readiness signals.** With `cniPlugin: none`, NVKE skips both the Container Network Interface (CNI) plugin and kube-proxy. NVKE can report the cluster as provisioned before all three nodes have registered. Wait until Kubernetes lists all three nodes, even if they're `NotReady`. After installing Cilium, verify that all three are `Ready` and CoreDNS is running.

Use this setup only for development and evaluation. Google Cloud is outside NVKE's [supported infrastructure providers](../../docs/operate/infrastructure-providers.md).

[What is NVKE](../../docs/overview/what-is-nvke.md) introduces workload clusters, node pools, and the node agent. The node agent (`nvke-agent`) is the service on each node that runs kubeadm and installs the cluster's components when the NVKE controller asks.

The example names the workload cluster `example-wl`. Budget for the following resources in addition to the management VM.

| Resource | Name | Purpose |
|---|---|---|
| Three VMs with 50 GB disks | `example-wl-cp-<SUFFIX>`, `example-wl-w-<SUFFIX>` | One control-plane node and two workers, type `e2-standard-4`, on the stock Ubuntu 24.04 image, with internal addresses only. |
| Internal load balancer | `example-wl-api-internal`, `example-wl-apiserver-<ZONE>` | CAPG provisions an address, forwarding rule, backend service, health check, and instance group. This guide connects directly to the control-plane VM. |

The VMs and the forwarding rule are billed for as long as the cluster exists. Stopping the management VM does not stop them.

## Before you begin

- Run the [management plane checks](capg-install.md#verify). Confirm that `nvkectl get clusters` shows no workload clusters and the management VM's service account still has both [project roles](prepare.md#prepare-the-project).
- Allow another 12 vCPUs, 150 GB of balanced persistent disk, and four free addresses in the subnet for the three VMs and the load balancer.
- Use a root Bash shell on the management VM unless a step says **workstation**. Keep the same shell open. Confirm `python3 -c 'import yaml'` succeeds before you start.
- Choose a [Cilium release compatible with your Kubernetes version](https://docs.cilium.io/en/stable/network/kubernetes/compatibility/) before creating billable resources. Check the documentation for that release. This guide assumes you're familiar with Cilium.

> **Use a trusted subnet.** The node agent accepts plaintext calls on port 15005 and can run commands as root. Other machines on the subnet can reach it. Anyone who can read instance metadata, including pods on the node, can read the first-boot script. Keep secrets out of the script.

## Set the names

1. Replace `<PROJECT_ID>` and match `REGION`, `ZONE`, and `PREFIX` to the [workstation settings](prepare.md#prepare-the-project). Choose a short, unique `CLUSTER` name using lowercase letters, digits, and hyphens. Use the same name on your workstation for verification and cleanup.

   ```bash
   export PROJECT='<PROJECT_ID>'
   export REGION=us-central1
   export ZONE=us-central1-a
   export PREFIX=example-nvke
   export CLUSTER=example-wl
   export NODE_SA="$PREFIX-node@$PROJECT.iam.gserviceaccount.com"
   export KUBECONFIG=/root/nvke-site/bootstrap/example-mgmt.kubeconfig
   export WL_KUBECONFIG="/dev/shm/$CLUSTER.kubeconfig"
   ```

   `KUBECONFIG` points to the management cluster. Leave it set. Commands for the workload cluster pass `--kubeconfig "$WL_KUBECONFIG"` explicitly. If you change shells, restore the variables, return to `/root/nvke-site/workload` once it exists, and repeat the checks that supply values to your next step.

2. Read the VM's address and the Kubernetes version of the checkout.

   ```bash
   export VM_IP="$(ip -4 route get 169.254.169.254 | awk '{for (i = 1; i < NF; i++) if ($i == "src") print $(i + 1)}')"
   export K8S_VERSION="$(awk -F'"' '/k8sVersion:/ {print $2; exit}' \
     /root/nvke-site/nvke/cli/internal/bootstrap/sitespec/template.yaml)"
   echo "$VM_IP $K8S_VERSION"
   ```

   Compare the address to `VM_IP` from preparation. Check that the template version matches the management node's Kubernetes version. This example uses that same version for the workload nodes.

## Serve the node agent's archive to the subnet

Each Ubuntu VM downloads the node agent during its first boot. Serve the archive from the same source revision as the NVKE controller. Keep the HTTP server available until the nodes have finished booting.

1. Copy the archive into a dedicated directory. HTTP clients on the subnet can read everything in it. Keep only the intended archive there and check that the source wildcard matches exactly one file.

   ```bash
   install -d -m 0755 /srv/nvke-node-artifacts
   install -m 0644 /root/nvke-site/nvke/agent/release/agent_*_amd64.tgz /srv/nvke-node-artifacts/
   ```

2. Serve the directory on the VM's internal address, from a unit that survives a restart.

   ```bash
   cat > /etc/systemd/system/nvke-node-artifacts.service <<EOF
   [Unit]
   Description=NVKE node agent archive over HTTP, internal address only
   After=network-online.target
   Wants=network-online.target

   [Service]
   User=nobody
   ExecStart=/usr/bin/python3 -m http.server 8080 --bind $VM_IP --directory /srv/nvke-node-artifacts
   Restart=always
   RestartSec=5

   [Install]
   WantedBy=multi-user.target
   EOF
   systemctl daemon-reload
   systemctl enable --now nvke-node-artifacts.service
   ```

   The preparation page's rule `example-nvke-allow-internal` already admits port 8080 from the subnet.

3. Check that the archive is served, and record its name and checksum.

   ```bash
   export AGENT_TGZ="$(basename /srv/nvke-node-artifacts/agent_*_amd64.tgz)"
   export AGENT_SHA256="$(sha256sum "/srv/nvke-node-artifacts/$AGENT_TGZ" | cut -d' ' -f1)"
   curl -s -o /dev/null -w '%{http_code}\n' "http://$VM_IP:8080/$AGENT_TGZ"
   ```

   Expect HTTP `200`. If you rebuild the agent, check that the directory contains only the new archive. Repeat this step, regenerate the first-boot script, and rebuild the request. A stale checksum stops the node before it can install the agent.

## Write the first-boot script

The cluster request carries a script for cloud-init to run as root on each VM. NVKE includes it in the machine's bootstrap data. CAPG supplies that data through instance metadata. The controller retries while the VM starts and the script installs the agent.

The script prepares the [node prerequisites](../../docs/operate/prepare-nodes.md) for this setup.

| The script installs | Why |
|---|---|
| `overlay`, `br_netfilter`, kernel parameters, and swap settings | Prepare the kernel for containers and packet forwarding and disable swap. |
| `containerd` with systemd cgroups, plus `kubelet`, `kubeadm`, and `kubectl` | Match the requested Kubernetes version so the agent can run `kubeadm`. |
| CNI binaries in `/opt/cni/bin` | Stage the standard plugins used in this example. Installing the binaries alone doesn't configure pod networking. |
| Node agent, installed last with `-d` | Let the controller contact the agent without mutual TLS, matching `spiffe.enabled: false`. |

The script writes no file in `/etc/cni/net.d`. Cilium writes its own when you install it.

1. Read the checksum of the CNI plugin archive.

   ```bash
   export CNI_PLUGINS_SHA256="$(curl -fsSL \
     https://github.com/containernetworking/plugins/releases/download/v1.6.0/cni-plugins-linux-amd64-v1.6.0.tgz.sha256 |
     cut -d' ' -f1)"
   echo "$CNI_PLUGINS_SHA256"
   ```

   Expect a 64-character hexadecimal digest. If it is empty or invalid, stop and check the download.

2. Write the script on the management VM. Keep the `@...@` placeholders for the next step.

   ```bash
   install -d -m 700 /root/nvke-site/workload
   cd /root/nvke-site/workload
   cat > node-prep.sh.in <<'SCRIPT'
   #!/usr/bin/env bash
   # First-boot preparation of a stock Ubuntu 24.04 VM on Compute Engine as an
   # NVKE node for a cluster with cniPlugin none. Runs once, as root, from
   # cloud-init. Writes no CNI configuration. Log: /var/log/nvke-node-prep.log
   set -Eeuo pipefail
   exec >>/var/log/nvke-node-prep.log 2>&1
   echo "=== node-prep start $(date -u +%FT%TZ)"
   trap 'echo "=== node-prep FAILED at line $LINENO $(date -u +%FT%TZ)"' ERR

   K8S_VERSION=@K8S_VERSION@
   CNI_PLUGINS=v1.6.0
   CNI_PLUGINS_SHA256=@CNI_PLUGINS_SHA256@
   ARTIFACTS=http://@VM_IP@:8080
   AGENT_TGZ=@AGENT_TGZ@
   AGENT_SHA256=@AGENT_SHA256@

   K8S_MINOR="v${K8S_VERSION%.*}"
   export DEBIAN_FRONTEND=noninteractive
   APT=(apt-get -o DPkg::Lock::Timeout=600 -o Acquire::Retries=5)
   WORK=$(mktemp -d)

   fetch() {
     curl -fsSL --retry 8 --retry-all-errors --connect-timeout 10 -o "$3" "$1"
     echo "$2  $3" | sha256sum -c -
   }

   echo "--- kernel modules, sysctls, swap"
   printf 'overlay\nbr_netfilter\n' >/etc/modules-load.d/k8s.conf
   modprobe overlay
   modprobe br_netfilter
   cat >/etc/sysctl.d/99-kubernetes.conf <<'EOF'
   net.bridge.bridge-nf-call-iptables  = 1
   net.bridge.bridge-nf-call-ip6tables = 1
   net.ipv4.ip_forward                 = 1
   EOF
   sysctl --system >/dev/null
   swapoff -a
   sed -i '/\bswap\b/s/^/#/' /etc/fstab

   echo "--- apt repositories"
   install -d -m 0755 /etc/apt/keyrings
   curl -fsSL --retry 8 --retry-all-errors "https://pkgs.k8s.io/core:/stable:/$K8S_MINOR/deb/Release.key" \
     -o /etc/apt/keyrings/kubernetes.asc
   curl -fsSL --retry 8 --retry-all-errors https://download.docker.com/linux/ubuntu/gpg \
     -o /etc/apt/keyrings/docker.asc
   echo "deb [signed-by=/etc/apt/keyrings/kubernetes.asc] https://pkgs.k8s.io/core:/stable:/$K8S_MINOR/deb/ /" \
     >/etc/apt/sources.list.d/kubernetes.list
   echo "deb [arch=amd64 signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/ubuntu noble stable" \
     >/etc/apt/sources.list.d/docker.list

   echo "--- packages"
   "${APT[@]}" update
   K8S_PKG="$(apt-cache madison kubeadm | awk -v v="$K8S_VERSION" '$3 ~ "^" v "-" && n++ == 0 {print $3}')"
   "${APT[@]}" install -y "kubelet=$K8S_PKG" "kubeadm=$K8S_PKG" "kubectl=$K8S_PKG" \
     containerd.io conntrack cri-tools
   apt-mark hold kubelet kubeadm kubectl

   echo "--- containerd"
   containerd config default >/etc/containerd/config.toml
   sed -i 's/SystemdCgroup = false/SystemdCgroup = true/' /etc/containerd/config.toml
   grep -q 'SystemdCgroup = true' /etc/containerd/config.toml
   systemctl enable containerd
   systemctl restart containerd
   printf 'runtime-endpoint: unix:///run/containerd/containerd.sock\n' >/etc/crictl.yaml

   echo "--- CNI plugin binaries"
   fetch "https://github.com/containernetworking/plugins/releases/download/$CNI_PLUGINS/cni-plugins-linux-amd64-$CNI_PLUGINS.tgz" \
     "$CNI_PLUGINS_SHA256" "$WORK/cni.tgz"
   install -d -m 0755 /opt/cni/bin
   tar -C /opt/cni/bin -xzf "$WORK/cni.tgz"

   echo "--- NVKE agent, plaintext"
   fetch "$ARTIFACTS/$AGENT_TGZ" "$AGENT_SHA256" "$WORK/$AGENT_TGZ"
   tar -C "$WORK" -xzf "$WORK/$AGENT_TGZ"
   (cd "$WORK/${AGENT_TGZ%.tgz}" && bash ./agent-installer.sh -d)

   rm -rf "$WORK"
   echo "=== node-prep done $(date -u +%FT%TZ)"
   SCRIPT
   ```

3. Check the inputs and substitute them into the script. Run this block in the same shell. The subshell stops on a missing value without closing your SSH session.

   ```bash
   (
     set -eu
     : "${K8S_VERSION:?check the Kubernetes version}" "${VM_IP:?check the management address}"
     : "${AGENT_TGZ:?check the agent archive}" "${AGENT_SHA256:?check the agent digest}"
     : "${CNI_PLUGINS_SHA256:?check the CNI digest}"
     if ! [[ $AGENT_SHA256 =~ ^[[:xdigit:]]{64}$ && $CNI_PLUGINS_SHA256 =~ ^[[:xdigit:]]{64}$ ]]; then
       echo "Expected two 64-character SHA-256 digests" >&2
       exit 1
     fi
     sed -e "s|@K8S_VERSION@|$K8S_VERSION|" -e "s|@CNI_PLUGINS_SHA256@|$CNI_PLUGINS_SHA256|" \
       -e "s|@VM_IP@|$VM_IP|" -e "s|@AGENT_TGZ@|$AGENT_TGZ|" -e "s|@AGENT_SHA256@|$AGENT_SHA256|" node-prep.sh.in > node-prep.sh
     bash -n node-prep.sh
     if grep -nE '@[A-Z0-9_]+@' node-prep.sh; then exit 1; fi
     wc -c node-prep.sh
   )
   ```

   Continue only if you see a byte count for `node-prep.sh` and no errors or remaining placeholders. The API allows 10,240 characters per file. The dry run below reports the character count. If the check fails, correct the inputs and repeat step 3. It reads the original template from `node-prep.sh.in` each time.

## Write the cluster request

The request describes the infrastructure in three places. The top-level `infra.cluster` defines the CAPG `GCPCluster`. The control plane and the worker pool each need their own `GCPMachineTemplate` and a copy of the same first-boot script. The worker pool doesn't inherit the control plane's settings.

1. From `/root/nvke-site/workload`, write the request. The two `sed` commands indent the script to fit each YAML block.

   ```bash
   SCRIPT_CP="$(sed 's/^/          /' node-prep.sh)"
   SCRIPT_POOL="$(sed 's/^/            /' node-prep.sh)"
   cat > "$CLUSTER.yaml" <<EOF
   name: $CLUSTER
   controlPlaneKubernetesVersion: $K8S_VERSION
   cniPlugin: none
   etcdEncrypted: false
   controlPlaneConfig:
     desiredCount: 1
     systemReservedMemory: "1Gi"
     infra:
       bootstrapFiles:
         - path: /usr/local/sbin/nvke-node-prep.sh
           permissions: "0755"
           content: |
   $SCRIPT_CP
       preKubeadmCommands:
         - /usr/local/sbin/nvke-node-prep.sh
       machineTemplate:
         apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
         kind: GCPMachineTemplate
         spec:
           template:
             spec:
               instanceType: e2-standard-4
               image: projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64
               rootDeviceSize: 50
               rootDeviceType: pd-balanced
               subnet: $PREFIX-subnet
               publicIP: false
               serviceAccounts:
                 email: $NODE_SA
                 scopes: ["https://www.googleapis.com/auth/cloud-platform"]
               additionalLabels:
                 purpose: $PREFIX
               additionalMetadata:
                 - key: block-project-ssh-keys
                   value: "TRUE"
   nodePools:
     - name: workers
       nodeNamePrefix: w
       desiredNodeCount: 2
       systemReservedMemory: "1Gi"
       infra:
         bootstrapFiles:
           - path: /usr/local/sbin/nvke-node-prep.sh
             permissions: "0755"
             content: |
   $SCRIPT_POOL
         preKubeadmCommands:
           - /usr/local/sbin/nvke-node-prep.sh
         machineTemplate:
           apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
           kind: GCPMachineTemplate
           spec:
             template:
               spec:
                 instanceType: e2-standard-4
                 image: projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64
                 rootDeviceSize: 50
                 rootDeviceType: pd-balanced
                 subnet: $PREFIX-subnet
                 publicIP: false
                 serviceAccounts:
                   email: $NODE_SA
                   scopes: ["https://www.googleapis.com/auth/cloud-platform"]
                 additionalLabels:
                   purpose: $PREFIX
                 additionalMetadata:
                   - key: block-project-ssh-keys
                     value: "TRUE"
   infra:
     cluster:
       apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
       kind: GCPCluster
       metadata:
         name: $CLUSTER
       spec:
         project: $PROJECT
         region: $REGION
         failureDomains: [$ZONE]
         additionalLabels:
           purpose: $PREFIX
         network:
           name: $PREFIX
           mtu: 1500
           autoCreateSubnetworks: false
           subnets:
             - name: $PREFIX-subnet
               region: $REGION
           firewall:
             defaultRulesManagement: Unmanaged
         loadBalancer:
           loadBalancerType: Internal
           internalLoadBalancer:
             subnet: $PREFIX-subnet
   EOF
   ```

   Keep these networking settings together.

   | Field | Value | Effect |
   |---|---|---|
   | `cniPlugin` | `none` | NVKE installs no CNI plugin and no kube-proxy. |
   | `cniVersion`, custom network ranges | Absent | The NVKE API refuses both with `none`. The pod range is `192.168.0.0/16` and the Service range is `10.96.0.0/12`, NVKE's defaults. |
   | `controlPlaneKubernetesVersion` | The checkout's version | The script installs the same version's packages. |

   Review the CAPG settings before you submit the request.

   | Setting | Why it matters | Without it |
   |---|---|---|
   | `network.mtu: 1500` | Match the MTU of the VPC you created. | CAPG fills in 1460, and the request describes a network that doesn't exist. |
   | `subnets` with a name and no `cidrBlock` | Refer to the existing subnet. Check the spelling against Google Cloud. | With a `cidrBlock`, CAPG tries to create a subnet with the mistyped name. With no `cidrBlock`, the same mistake fails the create. |
   | `firewall.defaultRulesManagement: Unmanaged` | Use the firewall rules you created. | CAPG tries to create two firewall rules. The management VM's service account has no permission to create them. |
   | `loadBalancerType: Internal` | Keep the load balancer private. | CAPG builds an external load balancer for the Kubernetes API server. |
   | `failureDomains` | Use the selected zone for the cluster. | CAPG can place machines in any zone of the region. |
   | `serviceAccounts.email` | Attach the workload node account, which this guide grants no project roles. | The nodes get the project's default service account, and a pod can read that account's token from the metadata server. |
   | `block-project-ssh-keys: "TRUE"` | Ignore project-wide SSH keys. The request supplies no instance keys. This setting alone doesn't disable every SSH access method. | Google Cloud applies the project's SSH keys to the nodes. |

   The request names no credential. CAPG acts as the management VM's service account.

2. Pass CAPG's objects through a server-side dry run on the management cluster.

   ```bash
   python3 - "$CLUSTER.yaml" <<'PY' | kubectl apply --dry-run=server -f -
   import sys, yaml
   r = yaml.safe_load(open(sys.argv[1]))
   cp = r["controlPlaneConfig"]["infra"]
   script = cp["bootstrapFiles"][0]["content"]
   print(f"first-boot script: {len(script)} characters of 10240 allowed", file=sys.stderr)
   cluster = r["infra"]["cluster"]
   cluster["metadata"]["namespace"] = "nvke-system"
   docs = [cluster]
   for owner, infra in [("control-plane", cp)] + [(p["name"], p["infra"]) for p in r.get("nodePools", [])]:
       same = infra["bootstrapFiles"][0]["content"] == script
       print(f"{owner}: first-boot script the same as the control plane's: {same}", file=sys.stderr)
       template = infra["machineTemplate"]
       template["metadata"] = {"name": f"{r['name']}-dry-run-{owner}", "namespace": "nvke-system"}
       docs.append(template)
   print(yaml.safe_dump_all(docs))
   PY
   ```

   **Check all three results before continuing.** The script must fit within 10,240 characters. Both copies must report `True`. Expect three successful server dry runs, one for the cluster and two for the machine templates.

   The management API server validates the CAPG objects without saving them. This check doesn't submit the full request to NVKE or confirm the Google Cloud subnet, permissions, or quota.

## Create the cluster

1. Confirm the project, zone, subnet, and service account in `$CLUSTER.yaml`. Submit the request once. It creates billable resources.

   ```bash
   nvkectl create cluster -f "$CLUSTER.yaml"
   ```

   The command prints the cluster's ID and returns at once. Provisioning continues in the background.

2. Repeat the following command until the `STATUS` column reads `Provisioned`. If the status stays `Provisioning`, [check the controller and CAPG logs](#if-provisioning-stalls) before submitting another request.

   ```bash
   nvkectl get clusters
   ```

   The create takes about three minutes. CAPG creates the load balancer and VMs, then cloud-init prepares the nodes. The NVKE controller uses the node agents to initialize the control plane and join the workers.

   CAPG briefly logged `Invalid value for field 'zone'` for workers in that run. If the error persists, check the zone and the CAPG log. Don't assume it will clear.

3. On the management VM, save the workload cluster's administrator kubeconfig. Use a new file so you don't overwrite an existing credential.

   ```bash
   (umask 077 && set -C && nvkectl get kubeconfig "$CLUSTER" > "$WL_KUBECONFIG")
   ```

   The file is in memory-backed `/dev/shm`. Treat it as a secret. If the command fails, check for an empty or partial file before retrying. The kubeconfig uses the control-plane VM's private address on port 6443.

4. Wait for **three nodes** before installing Cilium. A worker can register after NVKE reports the cluster as provisioned. Repeat this command until both workers and the control plane appear.

   ```bash
   kubectl --kubeconfig "$WL_KUBECONFIG" get nodes
   ```

   At this point all three nodes can be `NotReady` because the kubelet reports `cni plugin not initialized`. CoreDNS can remain `Pending`. If a node is missing, investigate [provisioning](#if-provisioning-stalls) before proceeding. This guide hasn't tested nodes joining after Cilium installation.

## Install Cilium

Run Helm on the management VM and target the workload cluster explicitly. With `WL_KUBECONFIG` empty, `kubectl` and Helm would use `KUBECONFIG`, which points to the management cluster. The commands in steps 1 and 3 fail with an error in that case. Check these four settings against the [Cilium guide for clusters without kube-proxy](https://docs.cilium.io/en/stable/network/kubernetes/kubeproxy-free/).

| Cilium must | Chart value | Why |
|---|---|---|
| Take pod ranges from Kubernetes | `ipam.mode: kubernetes` | Kubernetes has already given each Node a `/24` of `192.168.0.0/16` as its `podCIDR`. Cilium's own default pool, `10.0.0.0/8`, contains the node subnet and the Service range. |
| Serve Services itself | `kubeProxyReplacement: true` | NVKE installs no kube-proxy with `cniPlugin: none`. |
| Reach the Kubernetes API server at its own address | `k8sServiceHost`, `k8sServicePort` | With no kube-proxy, nothing serves the `kubernetes` Service address until Cilium runs. |
| Carry pod traffic between nodes in a tunnel | The chart's default, VXLAN on UDP 8472 | The VPC does not route pod addresses. The rule `example-nvke-allow-internal` admits UDP 8472 and Cilium's health port, TCP 4240, between nodes. A VPC with narrower rules needs both opened. |

1. Read the API server's address from the cluster.

   ```bash
   ENDPOINT="$(kubectl --kubeconfig "${WL_KUBECONFIG:?}" -n kube-system get cm kubeadm-config \
     -o jsonpath='{.data.ClusterConfiguration}' | awk '$1 == "controlPlaneEndpoint:" {print $2}')"
   echo "$ENDPOINT"
   ```

   Check that the output is the control-plane node's internal IPv4 address followed by `:6443`. Stop if the value is blank or differs from the endpoint in the workload kubeconfig.

2. Write the two values that are the same for every such cluster.

   ```bash
   printf 'ipam:\n  mode: kubernetes\nkubeProxyReplacement: true\n' > cilium-values.yaml
   ```

3. Replace both occurrences of `<CILIUM_VERSION>` with the compatible chart version you selected. Download the chart, then install it into the workload cluster.

   ```bash
   helm pull oci://quay.io/cilium/charts/cilium --version '<CILIUM_VERSION>'
   ```

   ```bash
   helm install cilium "cilium-<CILIUM_VERSION>.tgz" --namespace kube-system -f cilium-values.yaml \
     --set k8sServiceHost="${ENDPOINT%:*}" --set k8sServicePort="${ENDPOINT##*:}" \
     --kubeconfig "${WL_KUBECONFIG:?}"
   ```

   Helm sends the manifests to the workload API. Each node then pulls images through Cloud NAT and runs a Cilium agent. The exact set of pods, including Envoy, depends on the chart version and your values.

## How the workload cluster starts

The diagram shows who acts at each step, from the request to `Ready` nodes.

```mermaid
sequenceDiagram
    autonumber
    participant You as You, on the management VM
    participant N as NVKE controller
    participant C as CAPG
    participant G as Compute Engine
    participant V as Workload cluster nodes
    You->>N: nvkectl create cluster
    N->>C: GCPCluster, a Machine and first-boot data for each node
    C->>G: load balancer, then three instances
    G->>V: boot
    V->>V: cloud-init runs the first-boot script, node agent starts last
    loop until the node agent answers
        N->>V: preflight, gRPC on port 15005
    end
    N->>V: kubeadm init, then kubeadm join on the workers
    N-->>You: cluster provisioned, nodes NotReady
    You->>V: helm install of Cilium, through the cluster's API
    V-->>You: nodes Ready
```

The controller initiates the connection to each node agent. If the first call arrives before the agent starts, the controller retries. Check the node list directly to see when both workers have joined.

## Verify

1. Check the nodes.

   ```bash
   kubectl --kubeconfig "$WL_KUBECONFIG" get nodes -o wide
   ```

   Expect one control-plane node and two workers, all `Ready`. This takes about a minute after you install Cilium.

2. Check the pods.

   ```bash
   kubectl --kubeconfig "$WL_KUBECONFIG" get pods -A
   ```

   Check that CoreDNS, the control-plane pods, the Cilium operator, and a Cilium agent on each node are running and ready. Expect no `kube-proxy` pod.

3. Check one agent's [Cilium status](https://docs.cilium.io/en/stable/operations/troubleshooting/). To check a specific node, replace `ds/cilium` with the name of the Cilium agent pod on that node.

   ```bash
   kubectl --kubeconfig "$WL_KUBECONFIG" -n kube-system exec ds/cilium -- cilium-dbg status
   ```

   Look for `Cilium: Ok` and a working Kubernetes connection. If reachability shows `0/0` immediately after installation, wait for the first health probes and check again after about two minutes.

4. **On your workstation**, restore `PROJECT`, `ZONE`, and `CLUSTER` from [Set the names](#set-the-names). List the workload VMs.

   ```bash
   gcloud --project "$PROJECT" compute instances list --filter="name~^$CLUSTER-"
   ```

   Expect three running instances.

### How to interpret the results

- Cluster API reports `Provisioned` for machines even after Kubernetes reports `Ready`. The nodes lack provider IDs for Cluster API to match. Use the workload cluster's node and pod checks above to judge readiness.
- The load balancer listens on port 443, while the Kubernetes API uses 6443. Use the private control-plane endpoint in the workload kubeconfig for this example.

## Add a GPU node pool

GPU nodes join an existing cluster as another node pool. **This section is an outline, not a procedure. It hasn't been run as written.** It shows the pool's request and the command that creates it, and leaves GPU quota, capacity, and the GPU runtime to you.

The CAPG release this guide installs can't name a capacity reservation on a machine. The pool needs capacity that a VM can get without naming one: on-demand capacity, or a reservation that VMs consume automatically. See [Assumptions & Tradeoffs](README.md#assumptions--tradeoffs).

1. From `/root/nvke-site/workload`, write the pool's request. Replace `<CLUSTER_ID>` with the `ID` that `nvkectl get clusters` prints for the cluster. The example uses `a3-megagpu-8g`, a machine type that includes eight NVIDIA H100 GPUs.

   ```bash
   SCRIPT_GPU="$(sed 's/^/        /' node-prep.sh)"
   cat > "$CLUSTER-gpu-pool.yaml" <<EOF
   clusterID: <CLUSTER_ID>
   name: gpu
   nodeNamePrefix: gpu
   desiredNodeCount: 1
   nodeLabels:
     pool: gpu
   nodeTaints:
     - key: nvidia.com/gpu
       value: present
       effect: NoSchedule
   infra:
     bootstrapFiles:
       - path: /usr/local/sbin/nvke-node-prep.sh
         permissions: "0755"
         content: |
   $SCRIPT_GPU
     preKubeadmCommands:
       - /usr/local/sbin/nvke-node-prep.sh
     machineTemplate:
       apiVersion: infrastructure.cluster.x-k8s.io/v1beta1
       kind: GCPMachineTemplate
       spec:
         template:
           spec:
             instanceType: a3-megagpu-8g
             image: projects/ubuntu-os-accelerator-images/global/images/family/ubuntu-accelerator-2404-amd64-with-nvidia-595
             rootDeviceSize: 200
             rootDeviceType: pd-balanced
             subnet: $PREFIX-subnet
             publicIP: false
             onHostMaintenance: Terminate
             serviceAccounts:
               email: $NODE_SA
               scopes: ["https://www.googleapis.com/auth/cloud-platform"]
             additionalLabels:
               purpose: $PREFIX
             additionalMetadata:
               - key: block-project-ssh-keys
                 value: "TRUE"
   EOF
   ```

   These fields differ from the worker pool in the cluster request.

   | Field | Value | Why |
   |---|---|---|
   | `clusterID` | The cluster's ID | A pool request names its cluster by ID, not by name. |
   | `nodeTaints` | `nvidia.com/gpu`, `NoSchedule` | Keeps pods that don't tolerate the taint off the GPU nodes. |
   | `instanceType` | `a3-megagpu-8g` | The machine type brings its eight H100 GPUs, so the template lists no accelerators. |
   | `image` | Canonical's Ubuntu 24.04 accelerator image | The NVIDIA driver is already installed, so the first-boot script needs no driver step. |
   | `rootDeviceSize` | `200` | Leaves room for the GPU runtime's images and for workload images. |
   | `onHostMaintenance` | `Terminate` | A GPU VM can't live-migrate during host maintenance. |

2. Create the pool, then watch for its node.

   ```bash
   nvkectl create nodepool -f "$CLUSTER-gpu-pool.yaml"
   kubectl --kubeconfig "${WL_KUBECONFIG:?}" get nodes -l pool=gpu
   ```

   NVKE reports the pool as `Provisioned` as soon as it accepts the request, so use the node list to tell when the node has joined. To change the node count later, run `nvkectl patch nodepool gpu --cluster "$CLUSTER" --patch 'desiredNodeCount: <COUNT>'`.

3. Install a GPU runtime in the workload cluster. Kubernetes doesn't offer `nvidia.com/gpu` to pods until a device plugin runs on the node. The [NVIDIA GPU Operator](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/getting-started.html) installs one. Because the image has the driver, turn off the Operator's driver container with `driver.enabled=false`.

4. When you're done, delete the pool. NVKE removes its VMs.

   ```bash
   nvkectl delete nodepool gpu --cluster "$CLUSTER"
   ```

## Delete the cluster

**Keep the management VM running and leave its project roles in place.** CAPG needs them to delete the instances and load balancer. Removing the VM or its permissions first can leave billable resources behind.

1. On the **management VM**, check `$CLUSTER` and delete that workload cluster through NVKE. Cilium is removed along with the cluster.

   ```bash
   nvkectl delete cluster "$CLUSTER"
   ```

2. On the **management VM**, repeat this check until the workload cluster disappears. Deletion takes about two minutes.

   ```bash
   nvkectl get clusters
   ```

3. On your **workstation**, set `PROJECT` and `CLUSTER` to the same values you used above. Before you remove the management VM, check that none of the cluster's resources is left.

   ```bash
   for kind in instances disks addresses forwarding-rules backend-services health-checks instance-groups; do
     gcloud --project "${PROJECT:?}" compute "$kind" list --filter="name~^${CLUSTER:?}-" --format='value(name)'
   done
   ```

   The loop prints the name of each resource that is left, and no name when the delete removed them all. It stops with an error if `PROJECT` or `CLUSTER` isn't set. `gcloud` can warn that the filter key `name` was not present in any resource. That warning means the project has no resource of that kind.

4. Back on the **management VM**, remove the workload kubeconfig.

   ```bash
   rm -f "$WL_KUBECONFIG"
   ```

## If provisioning stalls

If `STATUS` stays `Provisioning` well past three minutes, read the cluster's conditions on the management VM.

```bash
nvkectl get clusters "$CLUSTER" -o yaml
```

The `provisioning` condition's message names what the controller is waiting for, such as `Waiting for a control plane node to be ready to join`. Then determine whether CAPG created the VMs and whether the controller can reach each node's agent. These checks help locate the failure. Recovery depends on the cause.

| Look at | Command | Tells you |
|---|---|---|
| The machines | `kubectl -n nvke-system get machines.cluster.x-k8s.io,gcpmachines` | Whether CAPG made the instances at all. |
| CAPG's log | `kubectl -n capg-system logs deploy/capg-controller-manager --since=10m` | Permission, quota and name errors from Google Cloud. |
| The NVKE controller's log | `kubectl -n nvke-controller logs deploy/nvke-controller --since=10m` | Which step is retrying, and the node agent's answer. |
| VM boot messages, from your workstation | `gcloud --project "$PROJECT" compute instances get-serial-port-output <NODE> --zone "$ZONE"` | Whether the VM booted and cloud-init started. The script redirects its own output to `/var/log/nvke-node-prep.log` on the node. |

For the last check, replace `<NODE>` with the Compute Engine instance name from the [workstation listing](#verify). Serial output doesn't include the script's private log. This setup doesn't provision SSH access to workload nodes. Reproducing the script on a separate diagnostic VM can help isolate a failure, but it won't recover the original log.

## What this setup does not cover

- **Control-plane replacement or redundancy.** Cilium agents depend on one control-plane VM's address. This setup doesn't use the load balancer as the API endpoint.
- **Changes after installation.** Apart from the [GPU node pool outline](#add-a-gpu-node-pool), this guide doesn't cover adding or removing pools, late joins, Kubernetes upgrades, or upgrading or uninstalling Cilium.
- **Sustained load.** This guide's checks stop at node and pod readiness. They don't run a workload or put the cluster under load.
- **Additional networking features.** This guide doesn't cover native routing, Hubble, transparent encryption, L7 policy, or Cilium's connectivity test. The setup uses an overlay and doesn't configure alias IP ranges for pod traffic.
- **Restrictive firewall rules.** The preparation guide allows all traffic inside the subnet.
- **Prebuilt node images.** On first boot each node needs the Ubuntu mirrors, `pkgs.k8s.io`, `download.docker.com`, `github.com`, and the management VM. If downloads keep failing, the agent won't start.
- **Google Cloud integration.** This setup installs no cloud controller manager or storage driver. Don't expect cloud provider IDs, automatic disk provisioning, or cloud load balancers for Kubernetes Services.

## Next steps

- [Access a workload cluster](../../docs/workload-clusters/access.md)
- [Infrastructure providers](../../docs/operate/infrastructure-providers.md)
