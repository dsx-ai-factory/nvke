# Install NVKE on Google Cloud with Cluster API Provider GCP

This page describes how to install NVIDIA Kubernetes Engine (NVKE) on one Compute Engine virtual machine (VM) in Google Cloud, with the upstream Cluster API Provider GCP (CAPG) installed to create the machines of workload clusters. You prepare the VM as a node, bootstrap a one-node management cluster on it, and install the management plane with the `infra` value of `supportedInfraProviders`, which [Infrastructure providers](../../docs/operate/infrastructure-providers.md) describes. Do it after [Prepare a Google Cloud project and VM for NVKE](prepare.md), to evaluate NVKE on Google Cloud or to develop against it there.

Google Cloud is not one of NVKE's infrastructure providers. With `infra`, the NVKE API accepts the Cluster API (CAPI) manifests a request carries, and the provider you install acts on them. You are done when the NVKE API answers on the VM with CAPG installed beside it. This page does not describe the cluster request or the preparation of workload cluster nodes; [Create a workload cluster on Google Cloud with Cilium](tenant-create-cilium.md) does.

The setup is for evaluation and development only. The node agent accepts plaintext calls, the NVKE API has no authentication, and one VM holds the management cluster and its database. Do not reuse it for a real installation. [Plan your installation](../../docs/operate/plan-installation.md) starts the real one. [What is NVKE](../../docs/overview/what-is-nvke.md) defines the management cluster, the seed cluster and the node agent, and "Write the site spec" in [Bootstrap the management cluster](../../docs/operate/bootstrap-management-cluster.md#write-the-site-spec) describes the site spec.

## Before you begin

- You have completed [Prepare a Google Cloud project and VM for NVKE](prepare.md): the VM runs, its service account holds the two project roles, and `nvkectl`, the node agent's archive, the images and the OVN-Kubernetes packages are built in `/root/nvke-site`.
- You have read [Infrastructure providers](../../docs/operate/infrastructure-providers.md).
- You are connected to the VM as root, as "Connect to the VM" on that page describes. Run every command on this page there, and run the bootstrap inside `tmux`, so that a dropped connection does not stop it.

## Prepare the VM as a node

The VM runs a stock Ubuntu image, not NVKE's node image, so you install what [Prepare nodes](../../docs/operate/prepare-nodes.md) expects the image to carry. The node agent runs without mutual TLS, which is the mode `nvkectl bootstrap site --disable-mtls` expects.

1. Give the VM a short static hostname.

   A Compute Engine VM takes its full DNS name as its hostname. A node name in the site spec is a single DNS label, and the node agent identifies the node by its hostname. `hack/gcp/short-hostname.sh` sets the first label as the static hostname, tells cloud-init to keep it, and points the short and the full name at the VM's address in `/etc/hosts`.

   ```bash
   /root/nvke-site/nvke/hack/gcp/short-hostname.sh
   hostname
   ```

   The script prints the hostname, the static hostname and the address the short name resolves to, which is the VM's address. `hostname` then prints the VM's name with no dots, `example-nvke-mgmt`.

2. Install the Kubernetes packages and containerd.

   ```bash
   K8S_VERSION="$(awk -F'"' '/k8sVersion:/ {print $2; exit}' \
     /root/nvke-site/nvke/cli/internal/bootstrap/sitespec/template.yaml)"
   echo "$K8S_VERSION"
   ```

   The command prints the Kubernetes version `nvkectl generate sitespec` writes, read from its template in the checkout. The packages must be the version the site spec names.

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

5. Install the Container Network Interface (CNI) plugin binaries.

   ```bash
   CNI_ARCHIVE=cni-plugins-linux-amd64-v1.6.0.tgz
   CNI_URL=https://github.com/containernetworking/plugins/releases/download/v1.6.0
   curl -fsSLo "/tmp/$CNI_ARCHIVE" "$CNI_URL/$CNI_ARCHIVE"
   echo "$(curl -fsSL "$CNI_URL/$CNI_ARCHIVE.sha256" | cut -d' ' -f1)  /tmp/$CNI_ARCHIVE" | sha256sum -c -
   install -d /opt/cni/bin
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

   The images package loads its images into a containerd with `ctr`. It looks for `ctr` in `/usr/local/bin` unless `NKE_CTR_BIN` names another path, and `containerd.io` installs it in `/usr/bin`. `CONTAINERD_ADDRESS` names the node's containerd for this command. Without it, `ctr` uses the build containerd that your shell's environment names, and the node has no OVN-Kubernetes image.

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

   `hosts.csv` holds the VM's name and its address, the `VM_IP` you set on your workstation. The command reads the address from the VM's route to the metadata server. `example-mgmt` is the management cluster's name. The thumbprint column stays empty, because `--disable-mtls` does not use it. The template reserves 16 GiB of memory for the system, sized for bare metal; `2Gi` leaves the rest of the VM's 32 GB to pods.

2. Validate the site spec.

   ```bash
   nvkectl bootstrap site -f sitespec.yaml --disable-mtls --dry-run
   ```

   The command prints the site spec and `Dry run: site spec is valid. No workflow dispatched.` The node's `name` is what `hostname` prints, `k8sVersion` is the version you installed and `cniName` is `ovn-kubernetes`. A one-node management cluster has no virtual IP address: the node's address is its API endpoint.

## Move the network interface onto an Open vSwitch bridge

OVN-Kubernetes needs the node's uplink on an Open vSwitch bridge that carries the node's address and default route. The node agent builds that bridge during the bootstrap when exactly one netplan file describes the interface. Ubuntu's Compute Engine image ships more than one, so you build the bridge first, and the agent then leaves the network as it finds it. Compute Engine also drops frames from any MAC address but the interface's, so the bridge takes that address.

1. Start the move with `hack/gcp/ovs-bridge.sh`.

   ```bash
   /root/nvke-site/nvke/hack/gcp/ovs-bridge.sh apply
   ```

   The move takes a few seconds and can interrupt your session. The script runs it in the background and puts the original network configuration back if the bridge does not carry the default route and reach the metadata server within two minutes.

2. Read the result. If your session stopped answering, run the `ssh` command of "Connect to the VM" in [Prepare a Google Cloud project and VM for NVKE](prepare.md#connect-to-the-vm) again and become root. The IAP tunnel stays up.

   ```bash
   /root/nvke-site/nvke/hack/gcp/ovs-bridge.sh status
   ```

   The log ends with `DONE`. The default route is on the bridge, `brens4` on this image, the bridge and `ens4` have the same MAC address and a maximum transmission unit (MTU) of 1500, and the metadata server answers. If the log ends with `ROLLED BACK`, the VM has its original network configuration, and the log names what failed. Fix that, then run `apply` again. If it ends with `ROLLBACK INCOMPLETE`, a step of putting the configuration back failed: read the log, then run `/root/nvke-site/nvke/hack/gcp/ovs-bridge.sh rollback`. If it ends with none of the three, the move is still running: wait and run `status` again. If the log stops changing, run the `rollback` command.

   If the VM does not answer after a few minutes, read its serial console from your workstation with `gcloud compute instances get-serial-port-output`.

## Bootstrap the management cluster

1. Run the bootstrap.

   ```bash
   source /etc/profile.d/nvke-gcp-runtime.sh
   cd /root/nvke-site/bootstrap
   nvkectl bootstrap site -f sitespec.yaml --disable-mtls
   ```

   `nvkectl` creates a seed cluster on the second containerd, installs a temporary copy of the management plane on it, and has that copy form the management cluster on the VM through the node agent. It then deletes the seed cluster. The command takes about five minutes on this VM. For about two of them, after the line `waiting for the cluster to finish provisioning`, it prints nothing while the node agent builds the node. The command waits up to 30 minutes for the node; `--timeout` changes that.

2. Wait for the command to finish.

   ```text
   Cluster "example-mgmt" is ready. Talk to it with:
     kubectl --kubeconfig example-mgmt.kubeconfig get nodes
   ```

   The command writes `example-mgmt.kubeconfig`, a break-glass administrator kubeconfig, and `example-mgmt-etcd-encryption-key.json`, the etcd encryption key, to the working directory. Both are secrets. Move the key file off the VM and keep it with the cluster's other credentials, as the command's output says.

   If the command fails, see "If the bootstrap fails" in [Bootstrap the management cluster](../../docs/operate/bootstrap-management-cluster.md#if-the-bootstrap-fails). If it prints nothing for more than ten minutes, it is still waiting for the node. From a second shell, write the seed cluster's kubeconfig as "Bootstrap diagnostics" in [Troubleshoot](../../docs/operate/troubleshoot.md#bootstrap-diagnostics) describes, and read the seed cluster's NVKE controller log with the command under "Management-plane logs" on that page. Its warnings and errors show why the node is not ready.

3. Check the node.

   ```bash
   export KUBECONFIG=/root/nvke-site/bootstrap/example-mgmt.kubeconfig
   kubectl get nodes -o wide
   ```

   One node is `Ready`, named `example-mgmt-cp-<SUFFIX>` with a random suffix, and its `INTERNAL-IP` is the VM's address.

## Install the management plane

The management cluster has Kubernetes and its pod network, and nothing else. Install storage, Cluster API, CAPG and the NVKE management plane, in this order. Set `KUBECONFIG` as in the previous step in every shell.

1. Install a default StorageClass. The management plane's database claims a 40 GiB volume from it.

   ```bash
   LPP_VERSION="$(make --no-print-directory -C /root/nvke-site/nvke print-LOCAL_PATH_PROVISIONER_VERSION)"
   kubectl apply -f "https://raw.githubusercontent.com/rancher/local-path-provisioner/$LPP_VERSION/deploy/local-path-storage.yaml"
   kubectl annotate storageclass local-path storageclass.kubernetes.io/is-default-class=true
   kubectl -n local-path-storage rollout status deploy/local-path-provisioner --timeout=180s
   ```

   `LPP_VERSION` is the `local-path-provisioner` version the checkout pins. `local-path-provisioner` keeps volumes in a directory on the node's disk, which is enough for one node.

2. Copy the NVKE controller image from the second containerd into the node's.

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

4. Install CAPG with no stored credential.

   ```bash
   GCP_B64ENCODED_CREDENTIALS="" clusterctl init --infrastructure gcp:v1.13.1 --wait-providers
   kubectl -n capg-system set env deploy/capg-controller-manager GOOGLE_APPLICATION_CREDENTIALS-
   kubectl -n capg-system rollout status deploy/capg-controller-manager --timeout=180s
   ```

   `clusterctl init` requires a credential value, so it gets an empty one. The second command removes the variable that points CAPG at that empty credential. CAPG then takes its identity from the metadata server, which answers with the VM's service account. Run the second command again after any upgrade of CAPG with `clusterctl`.

5. Write the deploy path.

   A deploy path is a directory that tells `deploy/nvke-deploy.sh` which manifests and Helm charts to install, in which order and with which values. This one has four items: the namespaces, PostgreSQL, Temporal and the NVKE controller. The Temporal item is the one the repository's own tests use, unchanged.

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

   A chart `path` is relative to the deploy path, so `../nvke` is the checkout beside it. Without `persistence.enabled: true` the database lives in the pod's scratch space and is lost when the pod restarts.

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

   The values that make this the `infra` setup:

   | Value | Setting | Effect |
   |---|---|---|
   | `image.repository`, `image.tag`, `image.pullPolicy` | The image you built, `IfNotPresent` | The node uses the copy in its containerd. |
   | `supportedInfraProviders` | `infra` | The NVKE API accepts a request that carries Cluster API manifests, here CAPG's. |
   | `capi.rbac.nico`, `capi.rbac.launchLayer`, `controllers.nico.enabled` | `false` | The built-in providers' custom resource definitions (CRDs) are not installed, so their grants and their reconciler are off. |
   | `spiffe.enabled`, `nvkeOIDCAuth.enabled` | `false` | Plaintext node agents and no API authentication, matching `--disable-mtls`. |
   | `cni.installAfterInit` | `true` | The node agent installs the CNI plugin from the packages on the node after `kubeadm init`. |
   | `secrets.createDbSecret` | `true` | The chart keeps the database connection string in a Secret. |

7. Generate the database password, in files only root can read.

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

   Run this step once. PostgreSQL keeps the password it is first installed with, so keep these files and pass them to any later install.

8. Install the deploy path.

   ```bash
   bash /root/nvke-site/nvke/deploy/nvke-deploy.sh install \
     --deploy-path /root/nvke-site/deploy-path \
     --kubeconfig "$KUBECONFIG" \
     --values-for controller=/root/nvke-site/values/controller.yaml \
     --values-for postgresql=/root/nvke-site/values/postgresql.yaml \
     --values-for temporal=/root/nvke-site/values/temporal.yaml
   ```

   Add `--dry-run` to print what the command would install without installing it. The script runs `helm upgrade --install` for each item in order. The install takes about a minute, and `postgresql`, `temporal` and `nvke-controller` each end with `STATUS: deployed`. You do not need the port-forward commands the NVKE controller chart prints.

9. Let the NVKE controller manage CAPG's kinds.

   The controller chart grants rights on the kinds of its built-in providers only. `hack/gcp/controller-capg-rbac.yaml` adds a ClusterRole and a binding for the controller's service account on `gcpclusters`, `gcpclustertemplates`, `gcpmachines` and `gcpmachinetemplates`.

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

CAPG holds no credential of its own. It asks the metadata server for a token, and the metadata server answers every caller on the VM, pods included, as the VM's service account. That is why the two project roles are enough for CAPG, and why every pod on the management cluster can use them. Run nothing on the management cluster that you do not trust with creating and deleting instances in the project.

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

4. Check that CAPG has no stored credential.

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

   The first command prints a JSON object whose `version` is the version `nvkectl version` prints. The second prints a header row and no clusters.

To remove the setup, follow "Remove the project resources" in [Prepare a Google Cloud project and VM for NVKE](prepare.md#remove-the-project-resources).

## Next steps

- [Create a workload cluster on Google Cloud with Cilium](tenant-create-cilium.md)
- [Infrastructure providers](../../docs/operate/infrastructure-providers.md)
- [Preview status and known limitations](../../docs/overview/preview-status.md)
- [Plan your installation](../../docs/operate/plan-installation.md)
