# Install NVKE on Google Cloud with Cluster API Provider GCP

Turn the VM from [Prepare a Google Cloud project and VM](prepare.md) into a one-node NVKE management cluster. You'll install Kubernetes and the OVN-Kubernetes pod network first. Then you'll deploy storage, Cluster API, Cluster API Provider GCP (CAPG), and the NVKE management plane.

When you finish, the NVKE API should respond on the VM and list no workload clusters. The [next guide](tenant-create-cilium.md) shows how to submit a cluster request with CAPG manifests.

[What is NVKE](../../docs/overview/what-is-nvke.md) introduces the management cluster, the seed cluster, and the node agent. The node agent (`nvke-agent`) is the service on each node that runs kubeadm and installs the cluster's components when the NVKE controller asks. The timings and failure notes on this page come from the test runs described in [What has been tested](README.md#what-has-been-tested). This page calls those runs "the evaluation".

> **For evaluation only.** One VM holds the cluster and its database. The node agent accepts plaintext calls, the NVKE API has no authentication, and pods can use the VM's Google Cloud permissions. Run only trusted workloads. For a production installation, see [Plan your installation](../../docs/operate/plan-installation.md).

## Before you begin

- Complete the [build checks](prepare.md#verify). Confirm that the three [helper files](README.md#files-used-during-installation) are in `/root/nvke-site/nvke/hack/gcp/` and that the VM's service account still has both project roles.
- [Connect to the VM](prepare.md#connect-to-the-vm) and become root. Run the commands on this page there unless a step explicitly directs you to your workstation. Use `tmux` for bootstrap.
- Keep the workstation terminal with the IAP tunnel open. The network change below can interrupt SSH.

This guide uses the `infra` option so that the request supplies its own Cluster API manifests. Google Cloud is outside NVKE's [supported infrastructure providers](../../docs/operate/infrastructure-providers.md).

## Prepare the VM as a node

Start with the stock Ubuntu VM. Install the components that an [NVKE node image](../../docs/operate/prepare-nodes.md#what-the-image-provides) would normally provide. This setup disables mutual TLS in both the node agent and `nvkectl bootstrap site`.

1. Give the VM a short static hostname.

   The site spec uses a single DNS label for the VM. If the VM's hostname includes a domain, the helper keeps the first label. It sets that name permanently, tells cloud-init to preserve it, and updates `/etc/hosts`. Run it before installing the node agent.

   ```bash
   /root/nvke-site/nvke/hack/gcp/short-hostname.sh
   hostname
   ```

   Check that the short name resolves to the VM's internal address and that `hostname` prints a name without dots, such as `example-nvke-mgmt`.

2. Install the Kubernetes packages and containerd.

   ```bash
   K8S_VERSION="$(awk -F'"' '/k8sVersion:/ {print $2; exit}' \
     /root/nvke-site/nvke/cli/internal/bootstrap/sitespec/template.yaml)"
   echo "$K8S_VERSION"
   ```

   Check that the version matches the [site spec template](../../cli/internal/bootstrap/sitespec/template.yaml). Use the same version for the Kubernetes packages and the site spec. Keep this shell open so the next commands can read `K8S_VERSION`.

   ```bash
   install -d -m 755 /etc/apt/keyrings
   curl -fsSL "https://pkgs.k8s.io/core:/stable:/v${K8S_VERSION%.*}/deb/Release.key" |
     gpg --dearmor -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg
   echo "deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://pkgs.k8s.io/core:/stable:/v${K8S_VERSION%.*}/deb/ /" \
     > /etc/apt/sources.list.d/kubernetes.list
   curl -fsSL https://download.docker.com/linux/ubuntu/gpg |
     gpg --dearmor -o /etc/apt/keyrings/docker.gpg
   echo "deb [arch=amd64 signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu noble stable" \
     > /etc/apt/sources.list.d/docker.list
   apt-get update
   PKG_VERSION="$(apt-cache madison kubeadm | awk -v v="$K8S_VERSION" '$3 ~ "^" v "-" {print $3; exit}')"
   apt-get install -y "kubelet=$PKG_VERSION" "kubeadm=$PKG_VERSION" "kubectl=$PKG_VERSION" \
     containerd.io conntrack cri-tools
   apt-mark hold kubelet kubeadm kubectl
   ```

3. Configure the node's containerd for the systemd cgroup driver.

   ```bash
   containerd config default > /etc/containerd/config.toml
   sed -i 's/SystemdCgroup = false/SystemdCgroup = true/' /etc/containerd/config.toml
   systemctl restart containerd
   systemctl enable containerd
   ```

4. Load the kernel modules, set the kernel parameters and turn swap off.

   ```bash
   modprobe overlay
   modprobe br_netfilter
   printf 'overlay\nbr_netfilter\n' > /etc/modules-load.d/k8s.conf
   cat > /etc/sysctl.d/99-kubernetes.conf <<'EOF'
   net.bridge.bridge-nf-call-iptables  = 1
   net.bridge.bridge-nf-call-ip6tables = 1
   net.ipv4.ip_forward                 = 1
   EOF
   sysctl --system
   swapoff -a
   sed -i '/\bswap\b/s/^/#/' /etc/fstab
   ```

5. Install the Container Network Interface (CNI) binaries used in the evaluation. The check is joined to the extraction, so an archive that fails its check isn't extracted. Look for `OK`.

   The `kubelet` package already installs these plugins through its `kubernetes-cni` dependency. This step replaces them with `v1.6.0`, the version the evaluation ran. Skipping the step is untested.

   ```bash
   CNI_ARCHIVE=cni-plugins-linux-amd64-v1.6.0.tgz
   CNI_URL=https://github.com/containernetworking/plugins/releases/download/v1.6.0
   curl -fsSLo "/tmp/$CNI_ARCHIVE" "$CNI_URL/$CNI_ARCHIVE"
   install -d /opt/cni/bin
   echo "$(curl -fsSL "$CNI_URL/$CNI_ARCHIVE.sha256" | cut -d' ' -f1)  /tmp/$CNI_ARCHIVE" | sha256sum -c - &&
     tar -C /opt/cni/bin -xzf "/tmp/$CNI_ARCHIVE"
   ```

6. Install Open vSwitch and the two OVN-Kubernetes packages you built.

   ```bash
   apt-get install -y openvswitch-switch
   ```

   ```bash
   CONTAINERD_ADDRESS=/run/containerd/containerd.sock NKE_CTR_BIN=/usr/bin/ctr \
     apt-get install -y /root/nvke-site/ovn/nvke-cni-ovn-charts-*.deb /root/nvke-site/ovn/nvke-cni-ovn-images-*.deb
   ```

   The package runs `ctr` to import the OVN-Kubernetes images. `NKE_CTR_BIN` selects the binary installed by `containerd.io`. `CONTAINERD_ADDRESS` directs it to the **node** runtime for this command only. The default in your shell points to the **build** runtime, whose images the kubelet can't see.

   ```bash
   ctr -a /run/containerd/containerd.sock -n k8s.io images ls -q | grep ovnkube
   ```

   The command prints the `localhost/nvke/ovnkube` image that the node's containerd holds.

7. Install the node agent without mutual TLS.

   ```bash
   tar -C /tmp -xzf /root/nvke-site/nvke/agent/release/agent_*_amd64.tgz
   (cd /tmp/agent_*_amd64 && bash ./agent-installer.sh -d)
   systemctl is-active nvke-agent
   ```

   The command prints `active`. `-d` is the installer's `--disable-mtls`.

## Write the site spec

1. Write the node list and generate the site spec.

   ```bash
   install -d -m 700 /root/nvke-site/bootstrap
   cd /root/nvke-site/bootstrap
   NODE_IP="$(ip -4 route get 169.254.169.254 | awk '{for (i = 1; i < NF; i++) if ($i == "src") print $(i + 1)}')"
   printf 'name,ip,tpm_ek_thumbprint\n%s,%s,\n' "$(hostname)" "$NODE_IP" > hosts.csv
   cat hosts.csv
   ```

   ```bash
   nvkectl generate sitespec example-mgmt --nodes hosts.csv \
     --set cluster.kubeletConfig.systemReservedMemory=2Gi > sitespec.yaml
   ```

   Check `hosts.csv` against the VM's short name and `VM_IP`. The command gets the address from the route to the metadata server. Leave the thumbprint empty for `--disable-mtls`.

   The [site spec](../../docs/operate/bootstrap-management-cluster.md#write-the-site-spec) names the cluster `example-mgmt`. The `2Gi` override reduces the memory reserved for the system from the template's `16Gi`, leaving more room for pods on this VM.

2. Validate the site spec.

   ```bash
   nvkectl bootstrap site -f sitespec.yaml --disable-mtls --dry-run
   ```

   The command prints the site spec and `Dry run: site spec is valid. No workflow dispatched.` The node's `name` is what `hostname` prints, `k8sVersion` is the version you installed and `cniName` is `ovn-kubernetes`. A one-node management cluster has no virtual IP address: the node's address is its API endpoint.

## Move the network interface onto an Open vSwitch bridge

OVN-Kubernetes needs the VM's address and default route on an Open vSwitch bridge. The node agent expects one matching netplan configuration for the uplink. The Ubuntu image used here had more than one. The [bridge helper](ovs-bridge.sh) sets up the bridge first and preserves the interface's MAC address.

> **SSH may disconnect.** Run this step before bootstrap, while the VM is still disposable. The helper runs in the background. It saves the original netplan files under `/var/lib/nvke-gcp-ovs-bridge/` and writes its log to `/var/log/nvke-gcp-ovs-bridge.log` on the VM. It attempts a rollback if the bridge checks fail. Recovery is not guaranteed.

1. Start the move once.

   ```bash
   /root/nvke-site/nvke/hack/gcp/ovs-bridge.sh apply
   ```

2. If SSH disconnects, wait for the network to settle. On your workstation, check that the IAP tunnel is running, then [reconnect and become root](prepare.md#connect-to-the-vm). Restart the tunnel if it exited.

   On the VM, check the result.

   ```bash
   /root/nvke-site/nvke/hack/gcp/ovs-bridge.sh status
   ```

   Read the last log entry **above** `== now`. The lines below that marker show the current network state.

   | Last entry | What to do |
   |---|---|
   | `DONE` | Confirm that the default route uses the bridge (for example, `brens4`), the bridge and uplink have the same MAC address and MTU 1500, and the metadata server returns the VM name. Only then continue to bootstrap. |
   | `ROLLED BACK` | The helper reported a successful rollback. Check that the original interface has the default route and the metadata server responds. Resolve the logged error before trying `apply` again. |
   | `ROLLBACK INCOMPLETE` | Stop, and don't bootstrap. A line above this entry, before the state lines, names the operation that failed. Use the next table to choose what to do. |
   | No final entry | Check `status` again. The helper allows two minutes from `applying` for the bridge checks. Network commands and rollback can take longer. A quiet log alone doesn't tell you whether the process exited. |

   After `ROLLBACK INCOMPLETE`, find the failed operation in the log. Run the helper from the same path as in step 1.

   | Logged line | State the helper left | What to do |
   |---|---|---|
   | `could not move the saved netplan files back; nothing else changed` | The original netplan files are still in `/var/lib/nvke-gcp-ovs-bridge/`, and the bridge configuration is still in `/etc/netplan/`. | Resolve the cause, then run `ovs-bridge.sh rollback`. |
   | `ovs-vsctl could not delete` followed by the bridge name | The original netplan files are back in `/etc/netplan/`. The helper kept its record of the bridge. | Run `ovs-bridge.sh rollback` again to retry the deletion. |
   | `netplan generate failed` or `netplan apply failed` | The original netplan files are back in `/etc/netplan/`, and the helper's own netplan file is removed. If the helper also deleted the bridge, `ovs-bridge.sh rollback` stops with `nothing to roll back`. | Fix the netplan error, then run `netplan apply`. Run `ovs-bridge.sh status` and check that the original interface has the default route and the metadata server responds. |

   A `rollback` that you run yourself reports on your terminal and doesn't write to the log. It succeeded if it prints the state lines and no `failed` or `could not` line. `status` keeps showing `ROLLBACK INCOMPLETE` as the last log entry until the next `apply`, so judge the repair by the state below `== now`. When the original interface has the default route again and the metadata server responds, continue as for `ROLLED BACK`.

   If the log names none of these operations, compare the state below `== now` with the `before:` entry at the top of the log. The evaluation didn't run any of these recoveries. If they don't restore the network, rebuilding the VM, described in the next step, starts again from a known state.

3. If there's no final entry after two minutes, check whether the detached process is still running.

   ```bash
   pgrep -af '[o]vs-bridge.sh run'
   ```

   If a process is running, don't start another move or rollback. If it exited without a final entry, inspect the log and the current state before taking further action. Don't bootstrap with an unverified network.

   **If SSH remains unavailable**, check the tunnel and VM status from your workstation. Serial port output can show boot messages, but the helper writes its log only on the VM. This guide has no tested procedure for repairing the network without access to the VM.

   If the VM is disposable, one option is to rebuild it. Preserve anything you need first. Recreate only the management VM with the existing SSH key and service account. Leave the network and IAM bindings in place. The replacement VM will have new host keys. [Check its fingerprints](prepare.md#connect-to-the-vm) before replacing the saved host key. Repeat the build and node preparation steps.

## Bootstrap the management cluster

1. Start bootstrap in `tmux`. If you reconnected, check for an existing session with `tmux ls` and reattach with `tmux attach -t nvke` if it's still running.

   ```bash
   source /etc/profile.d/nvke-gcp-runtime.sh
   cd /root/nvke-site/bootstrap
   nvkectl bootstrap site -f sitespec.yaml --disable-mtls
   ```

   `nvkectl` creates a temporary seed cluster on the build runtime. Its controller calls the node agent to form the management cluster. After bootstrap succeeds, `nvkectl` removes the seed cluster.

   In the evaluation, bootstrap took about five minutes, including two minutes of silence after `waiting for the cluster to finish provisioning`. The default timeout for provisioning is 30 minutes. Use `--timeout` to change it.

2. Wait for the command to finish.

   ```text
   Cluster "example-mgmt" is ready. Talk to it with:
     kubectl --kubeconfig example-mgmt.kubeconfig get nodes
   ```

   The command writes `example-mgmt.kubeconfig`, a break-glass administrator kubeconfig, and `example-mgmt-etcd-encryption-key.json`, the etcd encryption key, to the working directory. Both are secrets. Move the key file off the VM and keep it with the cluster's other credentials, as the command's output says.

   If the command prints nothing new for more than ten minutes, open another root shell and follow [Bootstrap diagnostics](../../docs/operate/troubleshoot.md#bootstrap-diagnostics) to get the **seed cluster's** kubeconfig. Use that kubeconfig to inspect the [controller logs](../../docs/operate/troubleshoot.md#management-plane-logs). If the command exits with an error, follow [If the bootstrap fails](../../docs/operate/bootstrap-management-cluster.md#if-the-bootstrap-fails) before retrying.

3. Check the node.

   ```bash
   export KUBECONFIG=/root/nvke-site/bootstrap/example-mgmt.kubeconfig
   kubectl get nodes -o wide
   ```

   One node is `Ready`, named `example-mgmt-cp-<SUFFIX>` with a random suffix, and its `INTERNAL-IP` is the VM's address.

## Install the management plane

The VM now runs Kubernetes and its pod network. Install the remaining components in order. In each new root shell, set `KUBECONFIG` to `/root/nvke-site/bootstrap/example-mgmt.kubeconfig`. Confirm that `kubectl get nodes` shows the single management node before applying changes.

1. Install a default StorageClass. The management plane's database claims a 40 GiB volume from it.

   ```bash
   LPP_VERSION="$(make --no-print-directory -C /root/nvke-site/nvke print-LOCAL_PATH_PROVISIONER_VERSION)"
   kubectl apply -f "https://raw.githubusercontent.com/rancher/local-path-provisioner/$LPP_VERSION/deploy/local-path-storage.yaml"
   kubectl annotate storageclass local-path storageclass.kubernetes.io/is-default-class=true
   kubectl -n local-path-storage rollout status deploy/local-path-provisioner --timeout=180s
   ```

   `LPP_VERSION` is the `local-path-provisioner` version the checkout pins. `local-path-provisioner` keeps volumes in a directory on the node's disk, which is enough for one node.

2. Copy the NVKE controller image from the build runtime into the node runtime.

   ```bash
   nerdctl save -o /root/nvke-site/nke-controller.tar nvke.local/nke-controller:site
   ctr -a /run/containerd/containerd.sock -n k8s.io images import /root/nvke-site/nke-controller.tar
   ctr -a /run/containerd/containerd.sock -n k8s.io images ls -q | grep nke-controller
   ```

   The last command prints `nvke.local/nke-controller:site`. The image goes through a file because `nerdctl save` into a pipe can end before `ctr` has read the whole image.

3. Install Cluster API.

   ```bash
   CAPI_VERSION="$(make --no-print-directory -C /root/nvke-site/nvke print-CAPI_VERSION)"
   clusterctl init --core "cluster-api:$CAPI_VERSION" --bootstrap "kubeadm:$CAPI_VERSION" \
     --control-plane "kubeadm:$CAPI_VERSION" --wait-providers
   kubectl -n cert-manager rollout status deploy/cert-manager-webhook --timeout=180s
   ```

   `CAPI_VERSION` is the Cluster API version the checkout pins. `clusterctl` also installs cert-manager. If `clusterctl init` reports a GitHub rate limit, set a GitHub token in `GITHUB_TOKEN` and run it again.

4. Configure CAPG to use the management VM's identity.

   ```bash
   GCP_B64ENCODED_CREDENTIALS="" clusterctl init --infrastructure gcp:v1.13.1 --wait-providers
   kubectl -n capg-system set env deploy/capg-controller-manager GOOGLE_APPLICATION_CREDENTIALS-
   kubectl -n capg-system rollout status deploy/capg-controller-manager --timeout=180s
   ```

   Supply an empty value to `clusterctl`, then remove `GOOGLE_APPLICATION_CREDENTIALS` so CAPG can obtain credentials from the VM's metadata server. After a `clusterctl` upgrade of CAPG, repeat the `set env` command and check the rollout again.

5. Create the deployment directory.

   `deploy/nvke-deploy.sh` reads `nvke-deploy.yaml` to determine what to install and in what order. Create the namespaces first, followed by PostgreSQL, Temporal, and the NVKE controller. Reuse the Temporal configuration from the repository's tests.

   ```bash
   install -d /root/nvke-site/deploy-path/nvke-base-config \
     /root/nvke-site/deploy-path/postgresql /root/nvke-site/deploy-path/controller
   cp -r /root/nvke-site/nvke/controller/deploy/capd-e2e/temporal /root/nvke-site/deploy-path/
   ```

   ```bash
   cat > /root/nvke-site/deploy-path/nvke-deploy.yaml <<'EOF'
   items:
     - {name: nvke-base-config, type: manifest}
     - {name: postgresql, type: helm}
     - {name: temporal, type: helm}
     - {name: controller, type: helm}
   EOF

   for ns in nvke-controller nvke-system postgres temporal; do
     printf -- '---\napiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n' "$ns"
   done > /root/nvke-site/deploy-path/nvke-base-config/00-namespaces.yaml
   ```

   ```bash
   cat > /root/nvke-site/deploy-path/postgresql/release.yaml <<'EOF'
   chart:
     name: postgresql
     path: ../nvke/controller/deploy/charts/postgresql
   release:
     name: postgresql
     namespace: postgres
   values:
     - values.yaml
   EOF

   cat > /root/nvke-site/deploy-path/postgresql/values.yaml <<'EOF'
   namespaceOverride: postgres
   fullnameOverride: postgres-postgresql
   auth:
     username: postgres
     database: postgres
   initdb:
     scripts:
       init-cwe.sql: |
         CREATE DATABASE "nvke-controller";
   persistence:
     enabled: true
     size: 40Gi
     storageClass: ""
   EOF
   ```

   ```bash
   cat > /root/nvke-site/deploy-path/controller/release.yaml <<'EOF'
   chart:
     name: nvke-controller
     path: ../nvke/controller/deploy/charts/controller
   release:
     name: nvke-controller
     namespace: nvke-controller
   values:
     - values.yaml
   EOF
   ```

   Chart paths are relative to the deployment directory, so `../nvke` points to the source checkout. Keep `persistence.enabled: true` so that PostgreSQL uses a volume instead of temporary pod storage. The volume lives on the VM's disk and won't protect the database if you delete that disk.

6. Write the NVKE controller's values.

   ```bash
   cat > /root/nvke-site/deploy-path/controller/values.yaml <<'EOF'
   image:
     repository: nvke.local/nke-controller
     tag: site
     pullPolicy: IfNotPresent
   imagePullSecrets: []
   supportedInfraProviders: infra
   capi:
     rbac:
       create: true
       nico: false
       launchLayer: false
   controllers:
     nico:
       enabled: false
   tenantAccess:
     enabled: true
   spiffe:
     enabled: false
   nvkeOIDCAuth:
     enabled: false
   cni:
     installAfterInit: true
   profiles:
     path: /profiles
     image:
       enabled: false
   secrets:
     createDbSecret: true
     dgxcTenantCredSecretName: ""
   fullnameOverride: nvke-controller
   namespaceOverride: nvke-controller
   nameOverride: nvke-controller
   serviceAccount:
     name: nvke-controller
   nvkeSystemNamespace:
     create: false
   metrics:
     networkPolicy:
       enabled: false
   serviceMonitor:
     enabled: false
   livenessProbe:
     httpGet:
       path: /api/version
       port: http
     initialDelaySeconds: 15
     periodSeconds: 20
   readinessProbe:
     httpGet:
       path: /api/version
       port: http
     initialDelaySeconds: 5
     periodSeconds: 10
   appDb:
     url: postgres-postgresql.postgres.svc.cluster.local:5432
     dbName: nvke-controller
     postgresUser: postgres
     sslMode: disable
   temporal:
     host: temporal-frontend.temporal.svc.cluster.local
     port: 7233
     cloudWorkflow:
       namespace: nvke-controller
       queue: nvke-controller-tasks
   identity:
     fieldManagerName: nvke-controller
     fieldManagerRebootMachineName: nvke-controller-reboot-machine
     fieldManagerMachineHealthIssueName: nvke-controller-machine-health-issue
     managedByLabelValue: nvke-controller
   teleport:
     managedByLabelValue: nvke-controller
     tokenNamePrefix: nvke-controller-
   EOF
   ```

   These settings determine how the controller runs and which requests it accepts.

   | Value | Setting | Effect |
   |---|---|---|
   | `image.repository`, `image.tag`, `image.pullPolicy` | The image you built, `IfNotPresent` | The node uses the copy in its containerd. |
   | `supportedInfraProviders` | `infra` | The NVKE API accepts a request that carries Cluster API manifests, here CAPG's. |
   | `capi.rbac.nico`, `capi.rbac.launchLayer`, `controllers.nico.enabled` | `false` | Skip the provider-specific permissions for NICo and LaunchLayer and disable the NICo controller. |
   | `spiffe.enabled`, `nvkeOIDCAuth.enabled` | `false` | Use plaintext node agent connections and disable API authentication in this setup. |
   | `cni.installAfterInit` | `true` | Schedule managed CNI installation after `kubeadm init`. A request with `cniPlugin: none` still leaves networking to you. |
   | `secrets.createDbSecret` | `true` | The chart keeps the database connection string in a Secret. |

7. Generate the database password **once**.

   **If PostgreSQL has already initialized, skip this step.** Reuse the original `controller.yaml`, `postgresql.yaml`, and `temporal.yaml` in `/root/nvke-site/values/`. Running the commands again replaces the password in all three files, but PostgreSQL keeps its original password. If the files are missing, recover the original credentials before retrying the installation.

   ```bash
   install -d -m 700 /root/nvke-site/values
   cd /root/nvke-site/values
   umask 077
   DB_PASSWORD="$(openssl rand -hex 24)"
   printf 'appDb:\n  postgresPassword: "%s"\n' "$DB_PASSWORD" > controller.yaml
   printf 'auth:\n  password: "%s"\n' "$DB_PASSWORD" > postgresql.yaml
   printf 'server:\n  config:\n    persistence:\n      default:\n        sql:\n          password: "%s"\n      visibility:\n        sql:\n          password: "%s"\n' \
     "$DB_PASSWORD" "$DB_PASSWORD" > temporal.yaml
   ```

8. Install the management plane. To preview the deployment first, add `--dry-run`. Treat any output containing credentials as sensitive.

   ```bash
   bash /root/nvke-site/nvke/deploy/nvke-deploy.sh install \
     --deploy-path /root/nvke-site/deploy-path \
     --kubeconfig "$KUBECONFIG" \
     --values-for controller=/root/nvke-site/values/controller.yaml \
     --values-for postgresql=/root/nvke-site/values/postgresql.yaml \
     --values-for temporal=/root/nvke-site/values/temporal.yaml
   ```

   The script applies the namespaces and runs `helm upgrade --install` for the charts in order. Look for `STATUS: deployed` for `postgresql`, `temporal`, and `nvke-controller`. In the evaluation, the install took about a minute. You can skip the chart's port-forward instructions because you'll call the API from the VM.

9. Grant the NVKE controller permission to manage CAPG resources.

   [controller-capg-rbac.yaml](controller-capg-rbac.yaml) binds a ClusterRole to the `nvke-controller` service account. It grants access to CAPG clusters, machines, and their templates in Kubernetes. CAPG uses the VM's separate Google Cloud identity to manage cloud resources.

   ```bash
   kubectl apply --server-side -f /root/nvke-site/nvke/hack/gcp/controller-capg-rbac.yaml
   ```

10. Point `nvkectl` at the NVKE API.

    ```bash
    API_IP="$(kubectl -n nvke-controller get svc nvke-controller -o jsonpath='{.spec.clusterIP}')"
    API_PORT="$(kubectl -n nvke-controller get svc nvke-controller -o jsonpath='{.spec.ports[?(@.name=="http")].port}')"
    nvkectl config set-site --name example-mgmt --url "http://$API_IP:$API_PORT" --kubeconfig "$KUBECONFIG"
    ```

    The NVKE API is a ClusterIP Service with no authentication in this setup, so you call it from the VM.

## What happens during the setup

The diagram shows where each part runs when the setup is complete, and whose identity CAPG uses.

```mermaid
flowchart LR
    ws["Workstation: gcloud, ssh"] -- "Identity-Aware Proxy tunnel" --> vm
    subgraph vm["VM example-nvke-mgmt"]
        direction TB
        build["Second containerd: image builds, seed cluster during the bootstrap"]
        subgraph mgmt["Management cluster, one node"]
            api["NVKE API and controller"]
            capi["Cluster API and CAPG"]
        end
        agent["nvke-agent"]
    end
    api -- "writes Cluster API objects" --> capi
    api -- "gRPC, port 15005" --> agent
    capi -- "token of the VM's service account" --> md["Metadata server"]
    capi -- "creates instances and load balancers" --> gce["Compute Engine API"]
```

CAPG requests a token for the VM's service account from the metadata server. Pods on this VM can request the same credentials. Only run workloads you trust with the ability to create and delete instances in the project.

## Verify

1. Check that every pod runs.

   ```bash
   kubectl get pods -A
   ```

   Every pod is `Running` or `Completed`. Temporal's server pods can restart while PostgreSQL starts.

2. Check that the database is on a volume.

   ```bash
   kubectl -n postgres get pvc
   ```

   One claim is `Bound`, with a capacity of `40Gi`.

3. Check the Cluster API providers.

   ```bash
   kubectl get providers.clusterctl.cluster.x-k8s.io -A
   ```

   The list holds `cluster-api` and `infrastructure-gcp` at the versions you installed. `nvkectl get providers` lists NVKE's built-in providers only, so CAPG has no row there.

4. Check that CAPG no longer points to a credentials file through its environment.

   ```bash
   kubectl -n capg-system set env deploy/capg-controller-manager --list
   ```

   The output has no `GOOGLE_APPLICATION_CREDENTIALS` line.

5. Check that the NVKE controller may create CAPG's objects.

   ```bash
   kubectl auth can-i create gcpclusters.infrastructure.cluster.x-k8s.io \
     --as=system:serviceaccount:nvke-controller:nvke-controller -n nvke-system
   ```

   The command prints `yes`.

6. Check that the NVKE API answers.

   ```bash
   API_IP="$(kubectl -n nvke-controller get svc nvke-controller -o jsonpath='{.spec.clusterIP}')"
   API_PORT="$(kubectl -n nvke-controller get svc nvke-controller -o jsonpath='{.spec.ports[?(@.name=="http")].port}')"
   curl -s "http://$API_IP:$API_PORT/api/version"
   nvkectl get clusters
   ```

   `curl` should return a JSON object with the same version as `nvkectl version`. On a new installation, `nvkectl get clusters` prints a header and no workload clusters.

To remove the setup, follow "Remove the project resources" in [Prepare a Google Cloud project and VM for NVKE](prepare.md#remove-the-project-resources).

## Next steps

- [Create a workload cluster on Google Cloud with Cilium](tenant-create-cilium.md)
- [Infrastructure providers](../../docs/operate/infrastructure-providers.md)
- [Preview status and known limitations](../../docs/overview/preview-status.md)
- [Plan your installation](../../docs/operate/plan-installation.md)
