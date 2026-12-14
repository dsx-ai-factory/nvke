# Create a workload cluster on Google Cloud with Cilium

This page describes how to create a workload cluster on Compute Engine through NVIDIA Kubernetes Engine (NVKE) and the upstream Cluster API Provider GCP (CAPG) with `cniPlugin: none`, and how to give that cluster its pod network with Cilium. Do it after [Install NVKE on Google Cloud with Cluster API Provider GCP](capg-install.md), on the VM that page leaves you with.

With `cniPlugin: none`, NVKE creates the cluster with no Container Network Interface (CNI) plugin and no kube-proxy, and reports it provisioned while its nodes are `NotReady`. The pod network is yours to install. You install Cilium with the cluster's kubeconfig, and the nodes become `Ready`. This page names the values Cilium needs from this cluster and shows one install command. It assumes you know Cilium and does not describe its options.

You are done when the cluster's three nodes are `Ready` and its CoreDNS pods run.

Google Cloud is not one of NVKE's infrastructure providers, and the setup is for evaluation and development only. [Infrastructure providers](../../docs/operate/infrastructure-providers.md) lists the supported set.

One request creates these resources in your project. Every name starts with the cluster's name, `example-wl` in the commands.

| Resource | Name | Purpose |
|---|---|---|
| Three VMs with 50 GB disks | `example-wl-cp-<SUFFIX>`, `example-wl-w-<SUFFIX>` | One control-plane node and two workers, type `e2-standard-4`, on the stock Ubuntu 24.04 image, with internal addresses only. |
| Internal load balancer | `example-wl-api-internal`, `example-wl-apiserver-<ZONE>` | An address, a forwarding rule, a backend service, a health check and an instance group. CAPG creates them for every cluster. NVKE does not use them. |

The VMs and the forwarding rule are billed for as long as the cluster exists. Stopping the management VM does not stop them.

## Before you begin

- You have completed [Install NVKE on Google Cloud with Cluster API Provider GCP](capg-install.md), and every check of its Verify section passes. `nvkectl get clusters` prints a header row and no clusters.
- The VM's service account still holds the two project roles from [Prepare a Google Cloud project and VM for NVKE](prepare.md). Without them NVKE accepts the request and no VM appears.
- Quota in the region for 12 more vCPUs and 150 GB of balanced persistent disk, and four free addresses in the subnet: three nodes and the load balancer.
- You have read [Infrastructure providers](../../docs/operate/infrastructure-providers.md).
- You are connected to the VM as root. Run every command on this page there unless a step says otherwise.
- You know how to install and operate Cilium.

> **Warning:** The node agent on a workload cluster node accepts plaintext calls on port 15005 from the whole subnet, as it does on the management VM, and the agent can run commands as root. The first-boot script is readable in instance metadata by anyone who can read instances in the project and by every pod on the node. Put no secret in it.

## Set the names

1. Set the variables the commands use, in every shell.

   ```bash
   export PROJECT=<PROJECT_ID>
   export REGION=us-central1
   export ZONE=us-central1-a
   export PREFIX=example-nvke
   export CLUSTER=example-wl
   export NODE_SA="$PREFIX-node@$PROJECT.iam.gserviceaccount.com"
   export KUBECONFIG=/root/nvke-site/bootstrap/example-mgmt.kubeconfig
   export WL_KUBECONFIG="/dev/shm/$CLUSTER.kubeconfig"
   ```

   `<PROJECT_ID>`, the region, the zone and the prefix are the values you used on the preparation page. `CLUSTER` is the workload cluster's name: lowercase letters, digits and hyphens. Every Compute Engine resource of the cluster starts with it, so keep it short and unique in the project. `KUBECONFIG` is the management cluster's kubeconfig. `WL_KUBECONFIG` is where a later step writes the workload cluster's.

2. Read the VM's address and the Kubernetes version of the checkout.

   ```bash
   export VM_IP="$(ip -4 route get 169.254.169.254 | awk '{for (i = 1; i < NF; i++) if ($i == "src") print $(i + 1)}')"
   export K8S_VERSION="$(awk -F'"' '/k8sVersion:/ {print $2; exit}' \
     /root/nvke-site/nvke/cli/internal/bootstrap/sitespec/template.yaml)"
   echo "$VM_IP $K8S_VERSION"
   ```

   The command prints the VM's internal address and the Kubernetes version the management cluster runs. The workload cluster uses the same version.

## Serve the node agent's archive to the subnet

A workload cluster node is a stock Ubuntu VM that prepares itself at its first boot. It needs the node agent built from the commit the NVKE controller runs. Nothing publishes that archive, so the management VM serves it to its own subnet.

1. Copy the archive you built into a directory of its own.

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

   The command prints `200`. If you rebuild NVKE, copy the new archive and run this step again: a node that boots with an old checksum never gets an agent.

## Write the first-boot script

The script is the whole customization of a node. It travels inside the cluster request. NVKE writes it into each machine's cloud-init data, CAPG puts that data in the instance's `user-data` metadata, and cloud-init runs the script once, as root, before the NVKE controller first calls the node.

For `cniPlugin: none` the script installs what [Prepare nodes](../../docs/operate/prepare-nodes.md) expects of any node and nothing for the pod network:

| The script installs | Why |
|---|---|
| The `overlay` and `br_netfilter` modules, three kernel parameters, swap off | Every Kubernetes node needs them. |
| `containerd` with the systemd cgroup driver, and `kubelet`, `kubeadm` and `kubectl` at the cluster's version | NVKE runs `kubeadm` through the node agent. |
| The CNI plugin binaries in `/opt/cni/bin` | Every NVKE node carries them. |
| The node agent, without mutual TLS, last | The controller waits for the agent, so an agent that answers means every earlier step succeeded. `-d` matches the controller's `spiffe.enabled: false`. |

The script writes no file in `/etc/cni/net.d`. Cilium writes its own when you install it.

1. Read the checksum of the CNI plugin archive.

   ```bash
   export CNI_PLUGINS_SHA256="$(curl -fsSL \
     https://github.com/containernetworking/plugins/releases/download/v1.6.0/cni-plugins-linux-amd64-v1.6.0.tgz.sha256 |
     cut -d' ' -f1)"
   echo "$CNI_PLUGINS_SHA256"
   ```

   The command prints a 64-character checksum.

2. Write the script.

   ```bash
   install -d -m 700 /root/nvke-site/workload
   cd /root/nvke-site/workload
   cat > node-prep.sh <<'SCRIPT'
   #!/usr/bin/env bash
   # First-boot preparation of a stock Ubuntu 24.04 VM on Compute Engine as an
   # NVKE node for a cluster with cniPlugin none. Runs once, as root, from
   # cloud-init. Writes no CNI configuration. Log: /var/log/nvke-node-prep.log
   set -euo pipefail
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
   K8S_PKG="$(apt-cache madison kubeadm | awk -v v="$K8S_VERSION" '$3 ~ "^" v "-" {print $3; exit}')"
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

3. Put your values in the script, and check it.

   ```bash
   sed -i -e "s|@K8S_VERSION@|$K8S_VERSION|" -e "s|@CNI_PLUGINS_SHA256@|$CNI_PLUGINS_SHA256|" \
     -e "s|@VM_IP@|$VM_IP|" -e "s|@AGENT_TGZ@|$AGENT_TGZ|" -e "s|@AGENT_SHA256@|$AGENT_SHA256|" node-prep.sh
   bash -n node-prep.sh && ! grep -nE '@[A-Z0-9_]+@' node-prep.sh && wc -c node-prep.sh
   ```

   The command prints the script's size and nothing else. The NVKE API accepts at most 10,240 characters in one file of a request, and this script is about 3,200. A line with `@` names a value that was empty when you ran `sed`.

## Write the cluster request

The request is an NVKE cluster request on the `infra` path: the control plane and each node pool carry an `infra` block with the first-boot script, the command that runs it and a CAPG `GCPMachineTemplate`, and a top-level `infra.cluster` carries a CAPG `GCPCluster`. NVKE applies CAPG's objects as you wrote them.

1. Write the request.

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

   The two `sed` commands indent the script for its two places in the file. The request holds the script twice because a node pool does not inherit the control plane's `infra` block.

   The fields that matter for `cniPlugin: none`:

   | Field | Value | Effect |
   |---|---|---|
   | `cniPlugin` | `none` | NVKE installs no CNI plugin and no kube-proxy. |
   | `cniVersion`, custom network ranges | Absent | The NVKE API refuses both with `none`. The pod range is `192.168.0.0/16` and the Service range is `10.96.0.0/12`, NVKE's defaults. |
   | `controlPlaneKubernetesVersion` | The checkout's version | The script installs the same version's packages. |

   The fields that keep CAPG from creating or changing what the preparation page made:

   | Field | Without it |
   |---|---|
   | `network.mtu: 1500` | CAPG fills in 1460, and the object describes a network that does not exist. |
   | `subnets` with a name and no `cidrBlock` | With a `cidrBlock`, a mistyped name creates a subnet. Without one, the create fails. |
   | `firewall.defaultRulesManagement: Unmanaged` | CAPG creates two firewall rules, which the VM's service account has no right to do. |
   | `loadBalancerType: Internal` | CAPG builds an external load balancer for the Kubernetes API server. |
   | `failureDomains` | CAPG may place machines in any zone of the region. |
   | `serviceAccounts.email` | The nodes get the project's default service account. The node account from the preparation page holds no role, so a token that a pod reads from the metadata server gives no access to the project. |
   | `additionalMetadata` | Project-wide SSH keys reach the node. With it, a node accepts no SSH login at all. |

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

   The command prints the script's size, `True` for each copy of the script, and one `created (server dry run)` line for the `GCPCluster` and for each of the two `GCPMachineTemplate` objects. It creates nothing. CAPG's schema and webhooks judge the objects, but the dry run does not call Google Cloud: a wrong subnet name, a missing role or missing quota shows only on the create.

## Create the cluster

1. Submit the request.

   ```bash
   nvkectl create cluster -f "$CLUSTER.yaml"
   ```

   The command prints the cluster's ID and returns at once. Provisioning continues in the background.

2. Watch the cluster until NVKE reports it provisioned.

   ```bash
   nvkectl get clusters
   ```

   Provisioning takes about three minutes. CAPG creates the load balancer and the three VMs in the first half minute, and the first-boot script takes about a minute on each node. The NVKE controller then runs `kubeadm init` on the control-plane node without kube-proxy, installs no CNI plugin, and joins the workers.

   > **Note:** For the first half minute CAPG logs `Invalid value for field 'zone'` for each worker. NVKE asks for all three machines before the cluster's network objects are ready, and CAPG retries. The errors stop by themselves.

3. Write the cluster's kubeconfig.

   ```bash
   (umask 077 && nvkectl get kubeconfig "$CLUSTER" > "$WL_KUBECONFIG")
   ```

   The file is an administrator's kubeconfig, in memory-backed storage that only root can read. Its server is the control-plane node's own address on port 6443, so it works from inside the VPC only.

4. Wait until the cluster lists all three nodes.

   ```bash
   kubectl --kubeconfig "$WL_KUBECONFIG" get nodes
   ```

   All three nodes are `NotReady`, which is the expected state: the kubelet reports `cni plugin not initialized`. The CoreDNS pods are `Pending`, and the cluster has no kube-proxy.

   > **Warning:** "Provisioned" does not mean every node has joined. A worker can register more than a minute after NVKE reports the cluster provisioned. Wait for three nodes in this list before you install Cilium. This page does not cover a node that joins after the install.

## Install Cilium

Cilium needs four facts about this cluster. The rest of its configuration is your choice.

| Cilium must | Chart value | Why |
|---|---|---|
| Take pod ranges from Kubernetes | `ipam.mode: kubernetes` | Kubernetes has already given each Node a `/24` of `192.168.0.0/16` as its `podCIDR`. Cilium's own default pool, `10.0.0.0/8`, contains the node subnet and the Service range. |
| Serve Services itself | `kubeProxyReplacement: true` | NVKE installs no kube-proxy with `cniPlugin: none`. |
| Reach the Kubernetes API server at its own address | `k8sServiceHost`, `k8sServicePort` | With no kube-proxy, nothing serves the `kubernetes` Service address until Cilium runs. |
| Carry pod traffic between nodes in a tunnel | The chart's default, VXLAN on UDP 8472 | The VPC does not route pod addresses. The rule `example-nvke-allow-internal` admits UDP 8472 and Cilium's health port, TCP 4240, between nodes. A VPC with narrower rules needs both opened. |

1. Read the API server's address from the cluster.

   ```bash
   ENDPOINT="$(kubectl --kubeconfig "$WL_KUBECONFIG" -n kube-system get cm kubeadm-config \
     -o jsonpath='{.data.ClusterConfiguration}' | awk '$1 == "controlPlaneEndpoint:" {print $2}')"
   echo "$ENDPOINT"
   ```

   The command prints the control-plane node's address and port 6443.

2. Write the two values that are the same for every such cluster.

   ```bash
   printf 'ipam:\n  mode: kubernetes\nkubeProxyReplacement: true\n' > cilium-values.yaml
   ```

3. Install Cilium through the workload cluster's API.

   ```bash
   helm pull oci://quay.io/cilium/charts/cilium --version <CILIUM_VERSION>
   ```

   ```bash
   helm install cilium "cilium-<CILIUM_VERSION>.tgz" --namespace kube-system -f cilium-values.yaml \
     --set k8sServiceHost="${ENDPOINT%:*}" --set k8sServicePort="${ENDPOINT##*:}" \
     --kubeconfig "$WL_KUBECONFIG"
   ```

   `<CILIUM_VERSION>` is a Cilium release that supports the cluster's Kubernetes version. Nothing runs on a node: Helm talks to the workload cluster's API from the management VM, and each node pulls Cilium's images from `quay.io` through the NAT gateway.

   The chart's defaults also turn on Hubble's server in each agent and run Envoy as a DaemonSet. Turn them off in your values if you do not want them.

## What happens during the create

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

A workload cluster node never connects to NVKE. The controller calls each node's agent, and it retries its first call 30 seconds, then one minute, then two minutes after the previous attempt returns. A first-boot script that ends just after an attempt therefore costs up to two minutes of waiting. That delay is why a worker can register after NVKE reports the cluster provisioned.

## Verify

1. Check the nodes.

   ```bash
   kubectl --kubeconfig "$WL_KUBECONFIG" get nodes -o wide
   ```

   All three nodes are `Ready`, about a minute after the install.

2. Check the pods.

   ```bash
   kubectl --kubeconfig "$WL_KUBECONFIG" get pods -A
   ```

   Every pod is `Running`: the CoreDNS pods, the four control-plane pods, and Cilium's operator, one agent per node and one Envoy pod per node. The list holds no `kube-proxy` pod.

3. Check Cilium's own view, with the tool you use for that.

   Wait about two minutes after the install first. Until each agent's first health probe, the agents report "0/0 reachable" for the cluster.

4. On your workstation, list what the cluster made in the project.

   ```bash
   gcloud --project "$PROJECT" compute instances list --filter="name~^$CLUSTER-"
   ```

   The list holds three running instances. Set `PROJECT` and `CLUSTER` on the workstation first.

Two things look wrong on a healthy cluster:

- **Cluster API reports the machines as `Provisioned`, never `Running`.** `kubectl -n nvke-system get machines.cluster.x-k8s.io` on the management cluster shows this for the cluster's whole life, because the nodes carry no provider ID for Cluster API to match. Judge the cluster by `nvkectl get clusters` and by its own nodes.
- **The load balancer's address does not answer.** CAPG publishes port 443 on it, and the Kubernetes API server listens on 6443. NVKE uses the control-plane node's own address, which is the one in the kubeconfig.

## Delete the cluster

1. Delete the cluster through NVKE.

   ```bash
   nvkectl delete cluster "$CLUSTER"
   ```

   NVKE deletes the node pool, the control-plane node and its own objects, and CAPG deletes the instances and the load balancer. You do not uninstall Cilium first; it goes with the cluster. The delete takes about two minutes.

2. Check that nothing is left, on the VM and then on your workstation.

   ```bash
   nvkectl get clusters
   ```

   ```bash
   gcloud --project "$PROJECT" compute instances list --filter="name~^$CLUSTER-"
   gcloud --project "$PROJECT" compute forwarding-rules list --filter="name~^$CLUSTER-"
   ```

   The first command prints a header row and no clusters. The other two print nothing.

3. Remove the kubeconfig.

   ```bash
   rm -f "$WL_KUBECONFIG"
   ```

> **Warning:** CAPG deletes with the same two project roles it creates with. Delete every workload cluster through NVKE before you remove the roles or the management VM, as [Remove the project resources](prepare.md#remove-the-project-resources) says. Otherwise the instances and the load balancer stay in the project and are billed until you remove them by hand.

## If the create does not move

`nvkectl get clusters` stays at "Waiting for a control plane node to be ready to join" while the controller has no answer from the control-plane node's agent. These are places to look, not a tested recovery.

| Look at | Command | Tells you |
|---|---|---|
| The machines | `kubectl -n nvke-system get machines.cluster.x-k8s.io,gcpmachines` | Whether CAPG made the instances at all. |
| CAPG's log | `kubectl -n capg-system logs deploy/capg-controller-manager --since=10m` | Permission, quota and name errors from Google Cloud. |
| The NVKE controller's log | `kubectl -n nvke-controller logs deploy/nvke-controller --since=10m` | Which step is retrying, and the node agent's answer. |
| The instance, from your workstation | `gcloud --project "$PROJECT" compute instances get-serial-port-output <NODE> --zone "$ZONE"` | Whether the VM booted and cloud-init ran. The script's own output is in `/var/log/nvke-node-prep.log` on the node, which you cannot read: a node accepts no SSH login. |

`<NODE>` is the instance's name from the first command. To read the script's log, create a VM by hand with the same image, subnet and service account, an SSH key of yours, and the script as its startup script.

## What this setup does not cover

- **More than one control-plane node, or a replaced one.** Cilium is given the control-plane node's own address, and every agent depends on it. CAPG's load balancer address was not tried as the API address.
- **Changes after the install.** Not tested: adding or removing a node pool on such a cluster, a node that joins after Cilium is installed, a Kubernetes upgrade by NVKE, and an upgrade or uninstall of Cilium.
- **Time and load.** The procedure was exercised on a three-node cluster that ran test pods for a few minutes.
- **Cilium beyond the defaults.** Not tested: native routing, Hubble, transparent encryption, L7 policy and Cilium's own connectivity test. Native routing needs each Node's `podCIDR` to equal an alias range of its VM, which NVKE does not arrange.
- **A VPC with narrow firewall rules.** The preparation page's rule admits everything inside the subnet.
- **A node image.** Every node boot installs its software from `pkgs.k8s.io`, `download.docker.com`, `github.com`, Ubuntu's mirrors and the management VM, and fails if one of them does not answer.
- **Google Cloud integration in the cluster.** The cluster has no cloud controller manager, no provider ID on its nodes, no storage driver and no Services of type `LoadBalancer`.

## Next steps

- [Access a workload cluster](../../docs/workload-clusters/access.md)
- [Infrastructure providers](../../docs/operate/infrastructure-providers.md)
- [Remove the project resources](prepare.md#remove-the-project-resources)
