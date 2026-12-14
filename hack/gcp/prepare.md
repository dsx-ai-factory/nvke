# Prepare a Google Cloud project and VM for NVKE

This page describes how to prepare a Google Cloud project and one Compute Engine virtual machine (VM) for NVIDIA Kubernetes Engine (NVKE), and how to build NVKE from source on that VM. Do it before [Install NVKE on Google Cloud with Cluster API Provider GCP](capg-install.md), which turns the VM into a one-node management cluster with the upstream Cluster API Provider GCP (CAPG) installed.

Google Cloud is not one of NVKE's infrastructure providers, and the setup is for evaluation and development only. Do not reuse it for a real installation. [Plan your installation](../../docs/operate/plan-installation.md) starts the real one. [What is NVKE](../../docs/overview/what-is-nvke.md) defines the management cluster, the seed cluster and the node agent.

You create these resources in your project. Every name starts with a prefix you choose, `example-nvke` in the commands.

| Resource | Name | Purpose |
|---|---|---|
| Virtual Private Cloud (VPC) network and subnet | `example-nvke`, `example-nvke-subnet` | The network of the VM and of every workload cluster node. |
| Cloud Router and Cloud NAT gateway | `example-nvke-router`, `example-nvke-nat` | Outbound access for machines that have no public address. |
| Firewall rules | `example-nvke-allow-iap-ssh`, `example-nvke-allow-internal`, `example-nvke-allow-healthchecks` | SSH through Identity-Aware Proxy (IAP), traffic inside the subnet, and load balancer health checks. |
| Service accounts | `example-nvke-mgmt`, `example-nvke-node` | The identity CAPG acts with, and an identity with no roles for workload cluster nodes. |
| VM | `example-nvke-mgmt` | The build host, the bootstrap host and the management cluster's one node. |
| Project role bindings | Two roles for `example-nvke-mgmt` | Let CAPG create instances and load balancers. |

## Before you begin

- A workstation with the Google Cloud CLI (`gcloud`), `ssh` and `ssh-keygen`, signed in to `gcloud` as yourself. You create no service account key.
- A Google Cloud project with billing and with the Compute Engine, Identity and Access Management (IAM), IAP and Cloud Resource Manager APIs enabled.
- Permission in the project to create networks, firewall rules, routers, instances and service accounts, to open an IAP tunnel (`roles/iap.tunnelResourceAccessor`), and to change the project's IAM policy.
- Quota in one region for 8 vCPUs and 200 GB of balanced persistent disk.
- An organization policy that allows one external address for Cloud NAT and the `ubuntu-os-cloud` image project.

> **Warning:** Every pod on the management cluster can use the project roles you grant to the VM's service account on this page, because pods reach the metadata server with the node's address. Run nothing on the management cluster that you do not trust with creating and deleting instances in the project.

The VM is billed while it runs. [Remove the project resources](#remove-the-project-resources) deletes everything you create here.

## Prepare the project

Run the commands in this section on your workstation. Every `gcloud` command names the project, so your `gcloud` configuration stays as it is.

1. Set the names the commands use.

   ```bash
   export PROJECT=<PROJECT_ID>
   export REGION=us-central1
   export ZONE=us-central1-a
   export PREFIX=example-nvke
   export SUBNET_RANGE=10.90.0.0/24
   export VM_IP=10.90.0.2
   export MGMT_SA="$PREFIX-mgmt@$PROJECT.iam.gserviceaccount.com"
   export NODE_SA="$PREFIX-node@$PROJECT.iam.gserviceaccount.com"
   export KEY_DIR="$HOME/.config/$PREFIX"
   ```

   `<PROJECT_ID>` is the ID of your project. `VM_IP` is an unused address in `SUBNET_RANGE`. If you change `SUBNET_RANGE`, keep it clear of `192.168.0.0/16` and `10.96.0.0/12`, the pod and service ranges a generated site spec has. Set the same values again in every shell you open for this page.

2. Create the network, the subnet and the NAT gateway.

   ```bash
   gcloud --project "$PROJECT" compute networks create "$PREFIX" \
     --subnet-mode=custom --bgp-routing-mode=regional --mtu=1500

   gcloud --project "$PROJECT" compute networks subnets create "$PREFIX-subnet" \
     --network="$PREFIX" --region="$REGION" --range="$SUBNET_RANGE" \
     --enable-private-ip-google-access

   gcloud --project "$PROJECT" compute routers create "$PREFIX-router" \
     --network="$PREFIX" --region="$REGION"

   gcloud --project "$PROJECT" compute routers nats create "$PREFIX-nat" \
     --router="$PREFIX-router" --region="$REGION" \
     --auto-allocate-nat-external-ips --nat-all-subnet-ip-ranges
   ```

   > **Warning:** Create the network with a maximum transmission unit (MTU) of 1500, the recommended value for this setup. With a VPC network's default MTU of 1460, the OVN-Kubernetes pod network of the management cluster does not start, and the bootstrap waits until its timeout.

3. Create the firewall rules.

   ```bash
   gcloud --project "$PROJECT" compute firewall-rules create "$PREFIX-allow-iap-ssh" \
     --network="$PREFIX" --direction=INGRESS --action=allow --rules=tcp:22 \
     --source-ranges=35.235.240.0/20 --target-tags="$PREFIX-ssh"

   gcloud --project "$PROJECT" compute firewall-rules create "$PREFIX-allow-internal" \
     --network="$PREFIX" --direction=INGRESS --action=allow --rules=all \
     --source-ranges="$SUBNET_RANGE"

   gcloud --project "$PROJECT" compute firewall-rules create "$PREFIX-allow-healthchecks" \
     --network="$PREFIX" --direction=INGRESS --action=allow --rules=tcp:6443 \
     --source-ranges=35.191.0.0/16,130.211.0.0/22
   ```

   The first rule admits SSH from IAP's forwarding range to instances with the tag `$PREFIX-ssh`. The second admits all traffic from the subnet's own range: the NVKE controller reaches the node agent on port 15005, nodes reach each other's Kubernetes API server and kubelet, and OVN-Kubernetes carries pod traffic between nodes. The third admits Google's load balancer health checks to the Kubernetes API server port of workload cluster nodes.

4. Create the two service accounts, and let the first attach the second to the VMs it creates.

   ```bash
   gcloud --project "$PROJECT" iam service-accounts create "$PREFIX-mgmt" \
     --display-name="NVKE management cluster VM and CAPG"

   gcloud --project "$PROJECT" iam service-accounts create "$PREFIX-node" \
     --display-name="NVKE workload cluster nodes, no roles"
   ```

   ```bash
   gcloud --project "$PROJECT" iam service-accounts add-iam-policy-binding "$NODE_SA" \
     --member="serviceAccount:$MGMT_SA" --role=roles/iam.serviceAccountUser
   ```

   If the last command reports that the service account does not exist, wait a few seconds and run it again. The node account holds no roles, so a token a pod reads on a workload cluster node gives no access to the project.

5. Create an SSH key for the VM, then the VM.

   ```bash
   install -d -m 700 "$KEY_DIR"
   ssh-keygen -t ed25519 -N '' -C nvke -f "$KEY_DIR/id_ed25519"
   printf 'nvke:%s nvke\n' "$(cut -d' ' -f1,2 "$KEY_DIR/id_ed25519.pub")" > "$KEY_DIR/ssh-keys.txt"
   ```

   ```bash
   gcloud --project "$PROJECT" compute instances create "$PREFIX-mgmt" --zone="$ZONE" \
     --machine-type=e2-standard-8 \
     --network-interface="subnet=$PREFIX-subnet,private-network-ip=$VM_IP,no-address" \
     --image-family=ubuntu-2404-lts-amd64 --image-project=ubuntu-os-cloud \
     --boot-disk-size=200GB --boot-disk-type=pd-balanced \
     --service-account="$MGMT_SA" --scopes=cloud-platform \
     --tags="$PREFIX-ssh" \
     --no-shielded-secure-boot --shielded-vtpm --shielded-integrity-monitoring \
     --metadata=enable-oslogin=FALSE,block-project-ssh-keys=TRUE \
     --metadata-from-file=ssh-keys="$KEY_DIR/ssh-keys.txt"
   ```

   The VM has no public address, and only the key you created opens it. The `cloud-platform` scope lets software on the VM use every role its service account holds.

6. Grant the VM's service account the two project roles CAPG needs.

   ```bash
   gcloud --project "$PROJECT" projects add-iam-policy-binding "$PROJECT" --condition=None \
     --member="serviceAccount:$MGMT_SA" --role=roles/compute.instanceAdmin.v1

   gcloud --project "$PROJECT" projects add-iam-policy-binding "$PROJECT" --condition=None \
     --member="serviceAccount:$MGMT_SA" --role=roles/compute.loadBalancerAdmin
   ```

   Each command adds one member to one role in the project's IAM policy and changes no other binding. In a project you share, tell its owners first. The roles must stay for as long as a workload cluster exists, because CAPG also deletes with them.

## Connect to the VM

1. On your workstation, open an IAP tunnel to the VM's SSH port in a terminal of its own, and leave it running.

   ```bash
   gcloud --project "$PROJECT" compute start-iap-tunnel "$PREFIX-mgmt" 22 \
     --local-host-port=localhost:2222 --zone="$ZONE"
   ```

2. Print the fingerprints of the VM's host keys from its serial console.

   ```bash
   gcloud --project "$PROJECT" compute instances get-serial-port-output "$PREFIX-mgmt" \
     --zone="$ZONE" | grep -A 5 'BEGIN SSH HOST KEY FINGERPRINTS'
   ```

3. Connect through the tunnel. Accept the host key only if `ssh` shows one of those fingerprints.

   ```bash
   ssh -i "$KEY_DIR/id_ed25519" -p 2222 -o IdentitiesOnly=yes \
     -o UserKnownHostsFile="$KEY_DIR/known_hosts" nvke@localhost
   ```

4. On the VM, become root. Every later command on the VM runs as root.

   ```bash
   sudo -i
   ```

5. Check that the VM reaches the internet and which service account it has.

   ```bash
   curl -sS -o /dev/null -w '%{http_code}\n' https://github.com
   curl -sS -H 'Metadata-Flavor: Google' \
     http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/email
   ```

   The first command prints `200`. The second prints the `example-nvke-mgmt` service account.

## Install the build and bootstrap tools

Run the commands in this section and in [Build NVKE](#build-nvke) on the VM as root. The image build and the OVN-Kubernetes package build take about five minutes each on this VM. Run them inside `tmux`, so that a dropped connection does not stop them.

1. Install the build packages and clone the repository.

   ```bash
   apt-get update
   apt-get install -y build-essential git dpkg-dev tmux jq curl ca-certificates gnupg
   ```

   ```bash
   install -d -m 700 /root/nvke-site
   git clone https://github.com/dsx-ai-factory/nvke.git /root/nvke-site/nvke
   ```

2. Read the tool versions and checksums the checkout pins.

   ```bash
   cd /root/nvke-site/nvke
   for pin in KIND_VERSION KIND_SHA256_AMD64 KUBECTL_VERSION KUBECTL_SHA256_AMD64 \
     CAPI_VERSION CLUSTERCTL_SHA256_AMD64 HELM_VERSION NERDCTL_VERSION NERDCTL_FULL_SHA256_AMD64; do
     export "$pin=$(make --no-print-directory "print-$pin")"
   done
   export GO_VERSION="$(awk '/^go / {print $2; exit}' go.work)"
   ```

   [Supported platforms and versions](../../docs/overview/supported-platforms.md) lists the same versions. Steps 3 to 5 read these variables. In another shell, run this step again.

3. Install Go.

   ```bash
   GO_ARCHIVE="go$GO_VERSION.linux-amd64.tar.gz"
   GO_SHA256="$(curl -fsSL 'https://go.dev/dl/?mode=json&include=all' |
     jq -r --arg f "$GO_ARCHIVE" '.[].files[] | select(.filename == $f) | .sha256')"
   curl -fsSLo "/tmp/$GO_ARCHIVE" "https://go.dev/dl/$GO_ARCHIVE"
   echo "$GO_SHA256  /tmp/$GO_ARCHIVE" | sha256sum -c -
   tar -C /usr/local -xzf "/tmp/$GO_ARCHIVE"
   ln -sf /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/
   ```

4. Install `kind`, `kubectl`, `clusterctl` and Helm.

   ```bash
   curl -fsSLo /tmp/kind "https://kind.sigs.k8s.io/dl/$KIND_VERSION/kind-linux-amd64"
   echo "$KIND_SHA256_AMD64  /tmp/kind" | sha256sum -c -
   install -m 0755 /tmp/kind /usr/local/bin/kind

   curl -fsSLo /tmp/kubectl "https://dl.k8s.io/release/$KUBECTL_VERSION/bin/linux/amd64/kubectl"
   echo "$KUBECTL_SHA256_AMD64  /tmp/kubectl" | sha256sum -c -
   install -m 0755 /tmp/kubectl /usr/local/bin/kubectl

   curl -fsSLo /tmp/clusterctl \
     "https://github.com/kubernetes-sigs/cluster-api/releases/download/$CAPI_VERSION/clusterctl-linux-amd64"
   echo "$CLUSTERCTL_SHA256_AMD64  /tmp/clusterctl" | sha256sum -c -
   install -m 0755 /tmp/clusterctl /usr/local/bin/clusterctl

   HELM_ARCHIVE="helm-$HELM_VERSION-linux-amd64.tar.gz"
   curl -fsSLo "/tmp/$HELM_ARCHIVE" "https://get.helm.sh/$HELM_ARCHIVE"
   echo "$(curl -fsSL "https://get.helm.sh/$HELM_ARCHIVE.sha256sum" | cut -d' ' -f1)  /tmp/$HELM_ARCHIVE" | sha256sum -c -
   tar -C /tmp -xzf "/tmp/$HELM_ARCHIVE" linux-amd64/helm
   install -m 0755 /tmp/linux-amd64/helm /usr/local/bin/helm
   ```

   The node agent also runs `helm`, to install the Container Network Interface (CNI) plugin's chart during the bootstrap.

5. Install a second containerd with `nerdctl` and `buildkitd`, apart from the one the node uses.

   The VM is a build host and a node at once. Image builds and the seed cluster run on this containerd; the kubelet uses the node's own, which a later section installs. Each has its own socket, data directory and CNI directory.

   ```bash
   NERDCTL_ARCHIVE="nerdctl-full-$NERDCTL_VERSION-linux-amd64.tar.gz"
   curl -fsSLo "/tmp/$NERDCTL_ARCHIVE" \
     "https://github.com/containerd/nerdctl/releases/download/v$NERDCTL_VERSION/$NERDCTL_ARCHIVE"
   echo "$NERDCTL_FULL_SHA256_AMD64  /tmp/$NERDCTL_ARCHIVE" | sha256sum -c -
   install -d /opt/nerdctl-full /etc/containerd-nerdctl /var/lib/containerd-nerdctl \
     /run/containerd-nerdctl /run/buildkit-nerdctl /etc/nerdctl
   tar -C /opt/nerdctl-full -xzf "/tmp/$NERDCTL_ARCHIVE"
   ln -sf /opt/nerdctl-full/bin/nerdctl /opt/nerdctl-full/bin/buildctl /usr/local/bin/
   /opt/nerdctl-full/bin/containerd config default | sed \
     -e 's#^root = .*#root = "/var/lib/containerd-nerdctl"#' \
     -e 's#^state = .*#state = "/run/containerd-nerdctl"#' \
     -e 's#/run/containerd/containerd.sock#/run/containerd-nerdctl/containerd.sock#' \
     > /etc/containerd-nerdctl/config.toml
   ```

   ```bash
   cat > /etc/systemd/system/containerd-nerdctl.service <<'EOF'
   [Unit]
   Description=containerd for image builds and the seed cluster
   After=network.target

   [Service]
   Environment=PATH=/opt/nerdctl-full/bin:/usr/sbin:/usr/bin:/sbin:/bin
   ExecStart=/opt/nerdctl-full/bin/containerd --config /etc/containerd-nerdctl/config.toml
   Restart=on-failure
   Delegate=yes
   KillMode=process
   OOMScoreAdjust=-999
   LimitNOFILE=infinity
   LimitNPROC=infinity
   LimitCORE=infinity
   TasksMax=infinity

   [Install]
   WantedBy=multi-user.target
   EOF

   cat > /etc/systemd/system/buildkit-nerdctl.service <<'EOF'
   [Unit]
   Description=buildkitd on the containerd for image builds
   After=containerd-nerdctl.service
   Requires=containerd-nerdctl.service

   [Service]
   Environment=PATH=/opt/nerdctl-full/bin:/usr/sbin:/usr/bin:/sbin:/bin
   ExecStart=/opt/nerdctl-full/bin/buildkitd \
     --addr unix:///run/buildkit-nerdctl/buildkitd.sock \
     --oci-worker=false --containerd-worker=true \
     --containerd-worker-addr /run/containerd-nerdctl/containerd.sock \
     --containerd-worker-namespace default
   Restart=on-failure
   KillMode=process

   [Install]
   WantedBy=multi-user.target
   EOF
   ```

   ```bash
   cat > /etc/nerdctl/nerdctl.toml <<'EOF'
   address = "unix:///run/containerd-nerdctl/containerd.sock"
   namespace = "default"
   cni_path = "/opt/nerdctl-full/libexec/cni"
   cni_netconfpath = "/etc/containerd-nerdctl/net.d"
   data_root = "/var/lib/containerd-nerdctl/nerdctl"
   EOF

   cat > /etc/profile.d/nvke-gcp-runtime.sh <<'EOF'
   export CONTAINERD_ADDRESS=/run/containerd-nerdctl/containerd.sock
   export BUILDKIT_HOST=unix:///run/buildkit-nerdctl/buildkitd.sock
   export CONTAINERD_NAMESPACE=default
   EOF
   ```

   ```bash
   systemctl daemon-reload
   systemctl enable --now containerd-nerdctl buildkit-nerdctl
   timeout 30 bash -c 'until [ -S /run/containerd-nerdctl/containerd.sock ] && [ -S /run/buildkit-nerdctl/buildkitd.sock ]; do sleep 1; done'
   source /etc/profile.d/nvke-gcp-runtime.sh
   nerdctl info
   ```

   `nerdctl info` prints the server's version without an error. The `cni_netconfpath` line keeps nerdctl's network configuration out of `/etc/cni/net.d`, which the node's containerd reads. The bootstrap stops if it finds nerdctl's files there.

6. Raise the inotify limits. The VM runs the seed cluster and the management cluster at once during the bootstrap.

   ```bash
   cat > /etc/sysctl.d/90-nvke-gcp-inotify.conf <<'EOF'
   fs.inotify.max_user_instances = 1024
   fs.inotify.max_user_watches = 1048576
   EOF
   sysctl --system
   ```

## Build NVKE

Build `nvkectl`, the node agent, the two images the bootstrap loads, and the OVN-Kubernetes packages from the checkout.

1. Build `nvkectl` and put it on `PATH`.

   ```bash
   cd /root/nvke-site/nvke
   export GOTOOLCHAIN=local OCI_BIN=nerdctl
   make -C cli build
   install -m 0755 cli/bin/nvkectl /usr/local/bin/nvkectl
   ```

   `GOTOOLCHAIN=local` keeps Go from downloading another toolchain than the one you installed. Steps 2 to 4 run in this directory with these two variables. In another shell, run the first two lines again.

2. Build the node agent's archive.

   ```bash
   make -C agent package-amd64
   ```

   The archive is `agent/release/agent_<VERSION>_amd64.tgz`, where `<VERSION>` is the version the build derives from the checkout.

3. Build the images, and give the NVKE controller image the name the install uses.

   ```bash
   make -C cli images
   nerdctl tag nke-controller:latest nvke.local/nke-controller:site
   ```

   No registry serves `nvke.local/nke-controller:site`. A later step copies the image into the node's containerd under this name.

4. Build the two OVN-Kubernetes packages.

   ```bash
   OCI_BIN=nerdctl controller/hack/ci/prepare-ovn-assets.sh /root/nvke-site/ovn
   ```

   The directory holds `nvke-cni-ovn-charts-*.deb` and `nvke-cni-ovn-images-*.deb`.

## Verify

Run these checks on the VM.

1. Check `nvkectl`.

   ```bash
   nvkectl version
   ```

   The command prints the version the build derived from the checkout.

2. Check the images.

   ```bash
   nerdctl images
   ```

   The list holds `nke-controller` and `cluster-api-provider-provisioned` with the tag `latest`, and `nvke.local/nke-controller` with the tag `site`.

3. Check the node agent's archive and the OVN-Kubernetes packages.

   ```bash
   ls /root/nvke-site/nvke/agent/release/agent_*_amd64.tgz /root/nvke-site/ovn/nvke-cni-ovn-*.deb
   ```

   The command lists the archive and the two packages.

## Remove the project resources

1. If you installed the management plane, delete every workload cluster through the NVKE API first, as [Create a workload cluster](../../docs/workload-clusters/create.md#delete-a-workload-cluster) describes, and wait until `nvkectl get clusters` prints an empty list. CAPG deletes each cluster's instances and load balancers, and it needs its project roles to do so.

2. On your workstation, stop the IAP tunnel and delete the VM.

   ```bash
   gcloud --project "$PROJECT" compute instances delete "$PREFIX-mgmt" --zone="$ZONE"
   ```

3. Remove the two project role bindings, then delete the service accounts.

   ```bash
   gcloud --project "$PROJECT" projects remove-iam-policy-binding "$PROJECT" --condition=None \
     --member="serviceAccount:$MGMT_SA" --role=roles/compute.instanceAdmin.v1

   gcloud --project "$PROJECT" projects remove-iam-policy-binding "$PROJECT" --condition=None \
     --member="serviceAccount:$MGMT_SA" --role=roles/compute.loadBalancerAdmin

   gcloud --project "$PROJECT" iam service-accounts delete "$MGMT_SA"

   gcloud --project "$PROJECT" iam service-accounts delete "$NODE_SA"
   ```

4. Delete the firewall rules, the NAT gateway, the router, the subnet and the network, in this order.

   ```bash
   gcloud --project "$PROJECT" compute firewall-rules delete \
     "$PREFIX-allow-iap-ssh" "$PREFIX-allow-internal" "$PREFIX-allow-healthchecks"

   gcloud --project "$PROJECT" compute routers nats delete "$PREFIX-nat" \
     --router="$PREFIX-router" --region="$REGION"

   gcloud --project "$PROJECT" compute routers delete "$PREFIX-router" --region="$REGION"

   gcloud --project "$PROJECT" compute networks subnets delete "$PREFIX-subnet" --region="$REGION"

   gcloud --project "$PROJECT" compute networks delete "$PREFIX"
   ```

5. Delete the SSH key directory, `$KEY_DIR`, from your workstation.

## Next steps

- [Install NVKE on Google Cloud with Cluster API Provider GCP](capg-install.md)
