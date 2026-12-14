# Prepare a Google Cloud project and VM for NVKE

Build NVIDIA Kubernetes Engine (NVKE) on the Compute Engine VM that will host your management cluster. Start on your workstation to set up networking, access, and the VM. Then connect to the VM to install the tools and build the artifacts for [installing NVKE and CAPG](capg-install.md).

Use a dedicated project for development or evaluation. Google Cloud is outside NVKE's [supported providers](../../docs/operate/infrastructure-providers.md). For a production deployment, start with [Plan your installation](../../docs/operate/plan-installation.md).

[What is NVKE](../../docs/overview/what-is-nvke.md) introduces the management cluster and the other NVKE components named in this guide. The timings and failure notes on this page come from the test runs described in [What has been tested](README.md#what-has-been-tested). This page calls those runs "the evaluation".

The examples use `example-nvke` as the resource prefix.

| Resource | Name | Purpose |
|---|---|---|
| Virtual Private Cloud (VPC) network and subnet | `example-nvke`, `example-nvke-subnet` | The network of the VM and of every workload cluster node. |
| Cloud Router and Cloud NAT gateway | `example-nvke-router`, `example-nvke-nat` | Outbound access for machines that have no public address. |
| Firewall rules | `example-nvke-allow-iap-ssh`, `example-nvke-allow-internal`, `example-nvke-allow-healthchecks` | SSH through Identity-Aware Proxy (IAP), traffic inside the subnet, and load balancer health checks. |
| Service accounts | `example-nvke-mgmt`, `example-nvke-node` | CAPG uses the management VM's account. The workload nodes use a separate account that this guide grants no project roles. |
| VM | `example-nvke-mgmt` | The build host, the bootstrap host and the management cluster's one node. |
| Project role bindings | Two roles for `example-nvke-mgmt` | Let CAPG create instances and load balancers. |

## Before you begin

On your workstation, install the Google Cloud CLI (`gcloud`), `ssh`, and `ssh-keygen`. Sign in to `gcloud` as yourself. You won't need a service account key.

Check the following before you create any resources.

- **Project.** Enable billing and the Compute Engine, Identity and Access Management (IAM), Identity-Aware Proxy (IAP), and Cloud Resource Manager APIs.
- **Permissions.** You need to create the resources in the table, change project and service account IAM policies, attach the management service account to the VM, read serial port output, and open an IAP tunnel (`roles/iap.tunnelResourceAccessor`).
- **Capacity.** Reserve quota for 8 vCPUs and 200 GB of balanced persistent disk in one region. The optional workload cluster needs another 12 vCPUs and 150 GB.
- **Network and image policies.** The project must allow an external address for Cloud NAT and images from `ubuntu-os-cloud`.
- **OS Login.** If the project [requires OS Login](https://docs.cloud.google.com/compute/docs/oslogin/manage-oslogin-in-an-org), stop here. Google Cloud rejects the VM creation command because it sets `enable-oslogin=FALSE`. The SSH instructions rely on a key in instance metadata, which [OS Login ignores](https://docs.cloud.google.com/compute/docs/oslogin/set-up-oslogin).
- **Secure Boot.** Separately, the VM command disables Secure Boot. Check that your project allows this setting. This setup has not been tested with Secure Boot enabled.

> **Use only trusted workloads.** Pods on the management VM can request credentials from the metadata server and use the VM's project roles to create and delete instances. The firewall also allows all traffic within the subnet.

The VM, disk, and network resources can incur charges. Follow [Remove the project resources](#remove-the-project-resources) when you're done.

## Prepare the project

Run the commands in this section on your workstation. Every `gcloud` command names the project, so your `gcloud` configuration stays as it is.

1. Replace `<PROJECT_ID>` with your project ID. Choose an unused prefix and a fresh key directory. Use a zone in the selected region and an unused `VM_IP` in `SUBNET_RANGE`. Keep the subnet separate from the pod range (`192.168.0.0/16`) and Service range (`10.96.0.0/12`).

   Run this block in each workstation terminal you use, including the one for cleanup.

   ```bash
   export PROJECT='<PROJECT_ID>'
   export REGION=us-central1
   export ZONE=us-central1-a
   export PREFIX=example-nvke
   export SUBNET_RANGE=10.90.0.0/24
   export VM_IP=10.90.0.2
   export MGMT_SA="$PREFIX-mgmt@$PROJECT.iam.gserviceaccount.com"
   export NODE_SA="$PREFIX-node@$PROJECT.iam.gserviceaccount.com"
   export KEY_DIR="$HOME/.config/$PREFIX"
   ```

2. Create the network, subnet, and NAT gateway.

   Keep `--mtu=1500`. With the default maximum transmission unit (MTU) of 1460, the management cluster's OVN-Kubernetes pod network failed to start in the evaluation and bootstrap timed out.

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

   The first rule allows IAP to reach port 22 on VMs tagged `$PREFIX-ssh`. The second allows all traffic from the subnet, including the NVKE controller's calls to the node agent on port 15005. The node agent (`nvke-agent`) is the service on each node that runs kubeadm and installs the cluster's components when the controller asks. The third allows Google Cloud health checks to reach port 6443 on workload nodes.

4. Create the management and workload service accounts. Allow the management account to attach the workload account to new VMs.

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

   If the binding fails because a new account doesn't exist yet, wait a few seconds and retry just the binding. This guide grants the node account no project roles. Check for inherited access if you use an existing project.

5. Generate a dedicated SSH key, then create the management VM. If `$KEY_DIR/id_ed25519` already exists, stop and choose a fresh directory to avoid overwriting another key.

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

   The VM has no public IP address. The command adds your key to instance metadata and blocks project-wide SSH keys. The `cloud-platform` scope lets software on the VM use the permissions of its service account.

6. Grant CAPG the project roles it needs to manage instances and load balancers. These bindings affect the entire project. Keep them until CAPG finishes deleting the last workload cluster.

   ```bash
   gcloud --project "$PROJECT" projects add-iam-policy-binding "$PROJECT" --condition=None \
     --member="serviceAccount:$MGMT_SA" --role=roles/compute.instanceAdmin.v1

   gcloud --project "$PROJECT" projects add-iam-policy-binding "$PROJECT" --condition=None \
     --member="serviceAccount:$MGMT_SA" --role=roles/compute.loadBalancerAdmin
   ```

## Connect to the VM

1. On your workstation, open an IAP tunnel to the VM's SSH port in a terminal of its own, and leave it running.

   ```bash
   gcloud --project "$PROJECT" compute start-iap-tunnel "$PREFIX-mgmt" 22 \
     --local-host-port=localhost:2222 --zone="$ZONE"
   ```

2. In a second workstation terminal, [set the same variables](#prepare-the-project) and read the VM's host key fingerprints from the serial console. If the fingerprints haven't appeared yet, wait for the first boot to finish and check again.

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

   Expect `200` and the full email address you assigned to `MGMT_SA`. If either differs, check the VM's network and service account before continuing.

## Install the build and bootstrap tools

Run the remaining setup commands on the VM as root. Use a Bash shell. The image and OVN-Kubernetes builds each took about five minutes in the evaluation. Start `tmux` after installing the packages so that the builds survive a dropped SSH connection.

1. Install the packages. The workload guide uses Python and PyYAML to check the request.

   ```bash
   apt-get update
   apt-get install -y build-essential git dpkg-dev tmux jq curl ca-certificates gnupg python3 python3-yaml
   ```

2. Start a `tmux` session. Run the remaining steps inside it.

   ```bash
   tmux new -s nvke
   ```

3. Clone NVKE and record the revision that `git rev-parse` prints, for troubleshooting.

   ```bash
   install -d -m 700 /root/nvke-site
   git clone https://github.com/dsx-ai-factory/nvke.git /root/nvke-site/nvke
   cd /root/nvke-site/nvke
   git rev-parse HEAD
   ```

4. Confirm that the checkout contains the [bootstrap fix](https://github.com/dsx-ai-factory/nvke/pull/2719) and the three helper files. Without the fix, the controller can fail to register the first node when mutual TLS is disabled.

   ```bash
   git merge-base --is-ancestor 34953af1849309e06c973e0fb334856039a1953b HEAD && echo "Bootstrap fix present"
   ls hack/gcp/{short-hostname.sh,ovs-bridge.sh,controller-capg-rbac.yaml}
   ```

   If `Bootstrap fix present` is missing, stop and choose a revision that includes the fix.

   **Only if the three helpers are missing while the guide is under review**, fetch the guide branch and compare the printed commit with the revision you reviewed in [PR #2732](https://github.com/dsx-ai-factory/nvke/pull/2732).

   ```bash
   git fetch origin refs/pull/2732/head
   git rev-parse FETCH_HEAD
   ```

   If the revision matches, copy just the three reviewed files. Keep the source checkout on the revision with the bootstrap fix. Review the scripts before running them as root.

   ```bash
   git restore --source=FETCH_HEAD --worktree -- hack/gcp/short-hostname.sh hack/gcp/ovs-bridge.sh hack/gcp/controller-capg-rbac.yaml
   ```

5. Read the tool versions and checksums the checkout pins.

   ```bash
   cd /root/nvke-site/nvke
   for pin in KIND_VERSION KIND_SHA256_AMD64 KUBECTL_VERSION KUBECTL_SHA256_AMD64 \
     CAPI_VERSION CLUSTERCTL_SHA256_AMD64 HELM_VERSION NERDCTL_VERSION NERDCTL_FULL_SHA256_AMD64; do
     export "$pin=$(make --no-print-directory "print-$pin")"
   done
   export GO_VERSION="$(awk '/^go / {print $2; exit}' go.work)"
   ```

   Use these versions throughout the build. In a new shell, repeat this step to restore the variables. See [Supported platforms and versions](../../docs/overview/supported-platforms.md) for context.

   **Stop on any download or checksum error.** Each `sha256sum` check is joined to the command that installs or extracts the file, so a file that fails its check isn't installed. Look for `OK` from each check. If a check prints `FAILED` or an error, stop, delete the download from `/tmp`, and repeat the step. A pasted block keeps running after a failed check, so read each check's output before you continue.

6. Install Go.

   ```bash
   GO_ARCHIVE="go$GO_VERSION.linux-amd64.tar.gz"
   GO_SHA256="$(curl -fsSL 'https://go.dev/dl/?mode=json&include=all' |
     jq -r --arg f "$GO_ARCHIVE" '.[].files[] | select(.filename == $f) | .sha256')"
   curl -fsSLo "/tmp/$GO_ARCHIVE" "https://go.dev/dl/$GO_ARCHIVE"
   echo "$GO_SHA256  /tmp/$GO_ARCHIVE" | sha256sum -c - &&
     tar -C /usr/local -xzf "/tmp/$GO_ARCHIVE" &&
     ln -sf /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/
   ```

7. Install `kind`, `kubectl`, `clusterctl` and Helm.

   ```bash
   curl -fsSLo /tmp/kind "https://kind.sigs.k8s.io/dl/$KIND_VERSION/kind-linux-amd64"
   echo "$KIND_SHA256_AMD64  /tmp/kind" | sha256sum -c - &&
     install -m 0755 /tmp/kind /usr/local/bin/kind

   curl -fsSLo /tmp/kubectl "https://dl.k8s.io/release/$KUBECTL_VERSION/bin/linux/amd64/kubectl"
   echo "$KUBECTL_SHA256_AMD64  /tmp/kubectl" | sha256sum -c - &&
     install -m 0755 /tmp/kubectl /usr/local/bin/kubectl

   curl -fsSLo /tmp/clusterctl \
     "https://github.com/kubernetes-sigs/cluster-api/releases/download/$CAPI_VERSION/clusterctl-linux-amd64"
   echo "$CLUSTERCTL_SHA256_AMD64  /tmp/clusterctl" | sha256sum -c - &&
     install -m 0755 /tmp/clusterctl /usr/local/bin/clusterctl

   HELM_ARCHIVE="helm-$HELM_VERSION-linux-amd64.tar.gz"
   curl -fsSLo "/tmp/$HELM_ARCHIVE" "https://get.helm.sh/$HELM_ARCHIVE"
   echo "$(curl -fsSL "https://get.helm.sh/$HELM_ARCHIVE.sha256sum" | cut -d' ' -f1)  /tmp/$HELM_ARCHIVE" | sha256sum -c - &&
     tar -C /tmp -xzf "/tmp/$HELM_ARCHIVE" linux-amd64/helm &&
     install -m 0755 /tmp/linux-amd64/helm /usr/local/bin/helm
   ```

   The node agent also runs `helm`, to install the Container Network Interface (CNI) plugin's chart during the bootstrap.

8. Set up a dedicated containerd for image builds and the temporary seed cluster.

   This VM will run two containerd instances. Install the build instance now with `nerdctl` and `buildkitd`. During bootstrap, `nvkectl` starts the seed cluster on the build instance, uses it to form the management cluster, and then removes it. The [installation guide](capg-install.md#prepare-the-vm-as-a-node) sets up the other instance for the kubelet. Separate sockets, data directories, and CNI configuration keep the build tools from changing the node's network.

   ```bash
   NERDCTL_ARCHIVE="nerdctl-full-$NERDCTL_VERSION-linux-amd64.tar.gz"
   curl -fsSLo "/tmp/$NERDCTL_ARCHIVE" \
     "https://github.com/containerd/nerdctl/releases/download/v$NERDCTL_VERSION/$NERDCTL_ARCHIVE"
   install -d /opt/nerdctl-full /etc/containerd-nerdctl /var/lib/containerd-nerdctl \
     /run/containerd-nerdctl /run/buildkit-nerdctl /etc/nerdctl
   echo "$NERDCTL_FULL_SHA256_AMD64  /tmp/$NERDCTL_ARCHIVE" | sha256sum -c - &&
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

9. Raise the inotify limits. The VM runs the seed cluster and the management cluster at once during the bootstrap.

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

   `GOTOOLCHAIN=local` uses the Go toolchain you installed. `OCI_BIN=nerdctl` selects the build runtime. If you change shells, repeat the `cd` and `export` commands before continuing.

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

Use this section only when you're finished with this setup. To keep going, [install the management plane](capg-install.md).

1. If you created workload clusters, [delete them through NVKE](tenant-create-cilium.md#delete-the-cluster) from the management VM. Wait for `nvkectl get clusters` to show no clusters and check Google Cloud for remaining resources. Keep the VM and its IAM bindings until CAPG finishes cleanup. Otherwise, billable resources can remain.

2. On your workstation, stop the IAP tunnel. In the terminal where you [set the project variables](#prepare-the-project), confirm `PROJECT`, `ZONE`, and `PREFIX` identify the resources you created with this guide. Then delete the management VM.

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

5. On your workstation, check the contents of `$KEY_DIR`. Remove only the SSH key pair, `ssh-keys.txt`, and `known_hosts` created for this setup. Remove the directory if it's empty.

## Next steps

- [Install NVKE on Google Cloud with Cluster API Provider GCP](capg-install.md)
