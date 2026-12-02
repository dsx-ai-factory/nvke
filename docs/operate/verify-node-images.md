# Verify node images before provisioning

This page describes how to make NVIDIA Kubernetes Engine (NVKE) refuse to provision a machine whose node image is not a disk that a signed NVIDIA Kubernetes Recipes (NVKR) Release published. Do this after you install the management plane and connect it to NVIDIA Infra Controller (NICo), and before you rely on the node images that your releases reference.

Before NVKE creates a NICo machine, it authenticates the NVKR Release that the machine's `MachineImage` names. It then checks that the image's iPXE script tells the imager to install exactly a disk that Release signed. The imager checks the disk bytes against that digest before it writes them. Verification is off by default.

| Setting | Behavior |
|---|---|
| `imageVerification.enabled: false` | No image is checked. This is the default. |
| `enabled: true`, `permissive: true` | Every image is checked. A failure is logged and counted, and the machine is still created. |
| `enabled: true`, `permissive: false` | An image that fails is refused, and no machine object is created for it. |

## Before you begin

- You have completed [Install the management plane](install-management-plane.md) and [Configure an infrastructure provider: NICo](provider-nico.md). You run the install and `kubectl` commands from the same `nvke/` checkout as there, with `KUBECONFIG` set to the management cluster.
- Your node images are published as NVKR Releases signed by NVKR's hosted pipeline. You have each Release's reference by digest, `<REGISTRY>/<REPOSITORY>@sha256:<DIGEST>`, and the identity of the pipeline that signs it. NVKR's [release quickstart](https://github.com/dsx-ai-factory/nvkr/blob/main/docs/release-quickstart.md#verify-against-an-accepted-policy) describes both. An image that is not published as an NVKR Release cannot pass verification.
- A Linux workstation with `nvkr` installed, built as the NVKR documentation describes, and the `cosign` executable it requires. `nvkr release verify` runs only on Linux.
- If the Release is in a private registry, you have a credential that can read it.
- The management cluster can reach the Release's registry and Sigstore's trust root, `https://tuf-repo-cdn.sigstore.dev`. Verification needs both every time the controller authenticates a Release; it does not work offline.
- You serve an imager EFI over HTTPS for each architecture you provision. The imager must check `image_sha` and stop before it writes the disk when the check fails. Use the imager that your NICo site qualifies.

## Write MachineImages that NVKE can verify

1. Authenticate the Release and list its disks.

   ```bash
   nvkr release verify --reference <RELEASE_REFERENCE> --lane pipeline-attested --scope authenticity \
     --identity '<SIGNER_IDENTITY>' --issuer https://token.actions.githubusercontent.com \
     --cosign <COSIGN_PATH> --cosign-digest <COSIGN_DIGEST> > release.json
   ```

   ```bash
   jq '.artifacts[] | select(.kind == "disk-image") | {name, os, arch, payloadDigest: .disk.payloadDigest}' release.json
   ```

   `<RELEASE_REFERENCE>` is the Release's reference by digest. `<SIGNER_IDENTITY>` is a regular expression for the signing pipeline's identity, for example `^https://github\.com/<OWNER>/<REPOSITORY>/\.github/workflows/<WORKFLOW>\.yml@refs/heads/main$`. `<COSIGN_PATH>` and `<COSIGN_DIGEST>` are the `cosign` executable and its sha256. Add `--anonymous` for a Release in a public registry. Each disk's `payloadDigest` is the signed sha256 of its QCOW2 file. A Release that does not authenticate makes `nvkr` exit non-zero and prints no disks.

2. Write the `MachineImage`. NVKR's [NVKE MachineImage template](https://github.com/dsx-ai-factory/nvkr/blob/main/inputs/catalogs/nvke/machineimage/machineimage.yaml.tmpl) renders an iPXE script in the form NVKE verifies. Add the `nvke.nvidia.com/nvkr-release` annotation, which names the Release, when you register it: NVKR does not write it.

   ```yaml
   metadata:
     name: example-node-image-amd64
     annotations:
       nvke.nvidia.com/nvkr-release: <RELEASE_REFERENCE>
   spec:
     operatingSystem:
       family: ubuntu
       version: "24.04"
     architecture: amd64
     buildDate: "2026-11-24"
     nico:
       ipxeScript: |
         #!ipxe
         chain https://boot.example.com/imager/qcow-imager-amd64.efi console=tty0 console=ttyS1,115200 pci=realloc=off reboot=pci loglevel=1 iommu=pt intel_iommu=on image_url=https://boot.example.com/images/example-node-image-amd64.qcow2 image_sha=<DISK_SHA256> disk_strategy={{ .DiskSelectionStrategy }} ds=nocloud-net;s=${cloudinit-url} update_grub_template=yes update_grub_cfg=yes
         boot
   ```

   `<DISK_SHA256>` is the disk's `payloadDigest` without the `sha256:` prefix, as 64 lowercase hex characters. Use the disk built for `spec.architecture`. `image_url` can point to any server you host the QCOW2 file on, because the imager checks the bytes against `image_sha`. The script must follow these rules:

   | Rule | Why |
   |---|---|
   | The first line is `#!ipxe`. Other lines are comments, blank, one `chain` command, or `boot` after it. | Any other command, including `set`, could fetch or run another program or change what `chain` receives. |
   | `chain` names the imager as a literal HTTPS URL, with no options. | The imager is the program that checks the disk, so NVKE checks which imager runs. |
   | Every argument is one the imager is meant to receive: `console`, `pci`, `reboot`, `loglevel`, `iommu`, `intel_iommu`, `iommu.passthrough`, `image_url`, `image_sha`, `disk_strategy`, `update_grub_template`, `update_grub_cfg`, or exactly `ds=nocloud-net;s=${cloudinit-url}`. | A verified script passes the imager only what NVKR's renderer emits, so NVKE checks exactly the settings the imager uses. |
   | `image_sha` and `image_url` appear exactly once, and no argument contains the name of another setting the imager reads. | Each setting the imager reads then has one value, and it is the value NVKE checked. |
   | `image_url` and `image_sha` come before the `ds=` argument, and the `chain` line is at most 1024 bytes. | NICo fills in `${cloudinit-url}` and adds a console argument when it serves the script. The order and the limit keep the checked arguments within the kernel's command-line size. |
   | The only iPXE variable is `${cloudinit-url}`, in the `ds=` argument. No argument contains quotes or backslashes. | A variable or escape is resolved on the machine, after NVKE checked the script. |
   | No word starts with `#` or is `;`, `&&` or `\|\|`, and the script is ASCII. A `;` inside a word, as in `ds=nocloud-net;s=${cloudinit-url}`, is fine. | iPXE ends a command at those words. The arguments after them never reach the imager, or another command runs. |
   | The only template action is `{{ .DiskSelectionStrategy }}`, as the whole value of `disk_strategy`. | NVKE fills it in when it creates the machine, so it cannot change the imager or the disk. |

   A script that sets iPXE variables and chains `${boot-loader}`, as many existing `MachineImage`s do, does not pass.

3. Register the `MachineImage` and its releases as described in [Build and host node OS images](build-node-images.md#register-the-image-for-provisioning). The `MachineImage` spec is immutable, so a new disk needs a new `MachineImage`.

## Turn on verification in permissive mode

1. If the Release is in a private registry, create a Secret with your registry credential in the controller's namespace.

   ```bash
   kubectl -n nvke-controller create secret docker-registry nvkr-registry \
     --docker-server=<REGISTRY> --docker-username=<USERNAME> --docker-password=<TOKEN>
   ```

2. Write `image-verification-values.yaml` next to your other values files.

   ```yaml
   imageVerification:
     enabled: true
     permissive: true
     imagers:
       amd64: ["https://boot.example.com/imager/qcow-imager-amd64.efi"]
       arm64: ["https://boot.example.com/imager/qcow-imager-arm64.efi"]
     nvkr:
       identity: '<SIGNER_IDENTITY>'
       registryCredentialsSecret: nvkr-registry
   ```

   `imagers` lists, per architecture, every imager URL your verified scripts may chain. The identity must match the signer's whole identity. Leave out `registryCredentialsSecret` for a public Release, which the controller then reads anonymously. The chart refuses to render when `enabled` is true without `nvkr.identity` or `imagers`, and when it is false with either set.

3. Run the install command again, as described in [Run the install again](install-management-plane.md#run-the-install-again), with the same flags and `--values-for controller=../image-verification-values.yaml` added.

   ```bash
   deploy/nvke-deploy.sh install --deploy-path deploy/nico --sitespec ../sitespec.yaml --stack-config ../stack-config.json --kubeconfig ../<CLUSTER_NAME>.kubeconfig \
     --values-for controller=../image-verification-values.yaml
   ```

   Pass this file on every later install, too. A file you leave out stops applying.

4. Wait for the rollout and check the startup log.

   ```bash
   kubectl -n nvke-controller rollout status deploy/nvke-controller
   ```

   ```bash
   kubectl -n nvke-controller logs deploy/nvke-controller | grep 'node-image verification pre-flight is enabled'
   ```

   The line carries `"permissive":true`. If the identity does not compile, an imager URL is not HTTPS or names an architecture other than `amd64` or `arm64`, or the controller image lacks `nvkr` or `cosign`, the controller does not start and logs `Invalid node-image verification configuration` with the reason.

## Find images that verification would refuse

In permissive mode, NVKE checks every image it provisions a NICo machine from and still creates the machine. Each failure is a log line:

```bash
kubectl -n nvke-controller logs deploy/nvke-controller | grep 'node image verification failed; creating the machine anyway'
```

The line names the image and the check that failed. The counter records every check:

```bash
kubectl -n nvke-controller exec deploy/nvke-controller -- wget -qO- http://127.0.0.1:9090/metrics | grep '^nvke_controller_image_verification_total'
```

`result="rejected"` counts images the controller would refuse. `result="error"` counts checks that could not finish, such as a registry outage, or the first machine from a Release while the controller is still authenticating it. Fix or replace each image that is rejected, by publishing a new `MachineImage` as in [Write MachineImages that NVKE can verify](#write-machineimages-that-nvke-can-verify). Turn off permissive mode only when `result="rejected"` stays at zero while every release you use provisions machines.

## Turn off permissive mode

1. Set `permissive: false` in `image-verification-values.yaml`.
2. Run the install command again with the same flags, and wait for the rollout as before. The startup log line carries `"permissive":false`.

## Verify

1. Create a node pool, or scale one up, with a release whose `MachineImage` you verified. The machine is provisioned, and the counter's `result="success"` count increases.
2. To see a refusal, provision from a `MachineImage` whose `image_sha` names a digest the Release did not sign. No NicoMachine is created for the node. List the nodes as in [Troubleshoot](troubleshoot.md#cluster-and-node-state): the node's `provisioning` condition message contains `node image verification failed` and the check that failed.

[`controller/hack/image-verification-demo/demo.sh`](../../controller/hack/image-verification-demo/demo.sh) shows these outcomes without a cluster. It runs the controller's `CreateMachine` and verifier against an in-memory management cluster, with only `nvkr` replaced by a stand-in, for a conforming, a tampered, an incompatible, an untrusted-signer and an unbindable image. It prints `PASS` or `FAIL` and what the controller did for each, and exits non-zero when any scenario fails. It needs Go and `python3`.

## What NVKE checks when it provisions a machine

The diagram shows where each check runs, from the `MachineImage` to the disk the machine boots from.

```mermaid
flowchart LR
    MI["MachineImage<br/>nvkr-release + iPXE script"] --> C["NVKE controller<br/>pre-flight"]
    C -->|nvkr release verify| R[("NVKR Release<br/>in the registry")]
    C -->|NicoMachine, if every check passes| N["CAPNICo and NICo"]
    N --> M["Machine boots iPXE,<br/>chains the imager"]
    M -->|downloads the QCOW2,<br/>checks image_sha| D["Disk"]
```

Before NVKE creates the NicoMachine, it checks the following, in this order:

1. The `nvke.nvidia.com/nvkr-release` annotation names a Release by sha256 digest.
2. An imager is listed for the image's architecture, and the iPXE script follows the rules above and chains one of them.
3. The Release authenticates under your signer identity: `nvkr release verify --scope authenticity` checks the signatures and production provenance of the Release and every output in it, without downloading disks.
4. `image_sha` is the signed digest of a Linux QCOW2 disk in that Release, built for the image's architecture.

The annotation only says which Release to check against. Pointing it at another Release passes only if that Release is also signed by your identity and contains the same disk.

Authenticating a Release can take minutes, so the controller runs it in the background, at most two at a time. Until it finishes, machines from that Release are refused and retried. A Release that authenticated stays authenticated until the controller restarts, since a Release referenced by digest cannot change. A failed authentication is tried again after a minute.

### Tool versions

The controller runs the `nvkr` and `cosign` that its image ships, so the set of checks changes only with the controller release. `controller/Dockerfile` pins both:

- `nvkr`, built from source at a pinned commit, as NVKR's release notes direct.
- `cosign` v3.1.6, sigstore's release binary, checked by sha256. NVKR documents and tests v3.1.3, whose release binaries are built with a Go and a `golang.org/x/net` that have critical advisories. `nvkr` checks the `cosign` digest it is given, not the version.

The image build keeps `cosign` on the version NVKR qualifies for the pinned `nvkr`, which it reads from the `nvkr` module. It allows a different `cosign` only when `controller/Dockerfile` records the deviation with an owner and a review date, and only as a newer patch of NVKR's minor line. The build fails once NVKR's own pin reaches or passes the deviation, so the controller returns to NVKR's `cosign` as soon as NVKR moves.

NVKE also departs from NVKR's error contract in one place: it retries exit code 19 (`NVKR-E-SIGNATURE-INVALID`), because `nvkr` reports a registry it cannot reach with the same code.

## Refusal messages

When a check fails and permissive mode is off, the node's `provisioning` condition message contains `node image verification failed: image <MACHINE_IMAGE>:` followed by the reason. [Troubleshoot](troubleshoot.md#cluster-and-node-state) shows how to list it. A refusal that cannot change on a retry stops the node's provisioning. Other failures are retried.

| The reason contains | Cause | Retried |
|---|---|---|
| `no nvke.nvidia.com/nvkr-release annotation` or `is not a release reference by sha256 digest` | The image does not name its Release by digest. | No |
| `iPXE script:` | The script breaks a rule in [Write MachineImages that NVKE can verify](#write-machineimages-that-nvke-can-verify). The text names the line and the rule. | No |
| `which is not configured for` or `no imager is configured for architecture` | The script chains an imager missing from `imageVerification.imagers` for its architecture. | No |
| `is not the signed digest of any disk in release` | `image_sha` names no disk the Release signed. | No |
| `built for linux/<ARCH> as qcow2, not` | `image_sha` names a disk built for another architecture. | No |
| `nvkr release verify exited 22`, `24`, `41`, `43` or `45` | `nvkr` refused the Release: `NVKR-E-VERIFY-FAILED`, `NVKR-E-UNTRUSTED-SIGNER`, `NVKR-E-RELEASE-INCOMPLETE`, `NVKR-E-UNVERIFIED-REF` or `NVKR-E-PROVENANCE-MISSING`. The text ends with `nvkr`'s own message. | No |
| `nvkr release verify exited <CODE>` for any other code, `did not finish`, `was stopped`, `running nvkr:`, or `creating nvkr workspace` | `nvkr` could not reach a verdict, for example because the registry is unreachable, the credential is refused, or the workspace is full. A signature that fails to verify also appears here, as exit code 19. | Yes |
| `decoding nvkr release verify output`, `nvkr result`, `nvkr authenticated`, or `printed more than` | `nvkr` printed a result this controller cannot use, which usually means `nvkr` and the controller do not match. | Yes |
| `release authentication is still running` | The first check of this Release has not finished. | Yes |

## What verification does not cover

- Authenticity does not establish whether a Release is withdrawn, revoked or qualified. To stop using a Release, remove its `MachineImage`s, or change the signer identity.
- NICo serves the iPXE script to the machine after NVKE checks it, and adds the site's serial console argument. Binding the script the machine runs is NICo's.
- The imager's own bytes are not checked. The allow-list only controls which URL the script chains. Binding the imager the machine runs is NICo's and the site firmware's.
- Verification checks the disk the imager writes. It does not check the machine's firmware, the cloud-init user data in your releases, or the components NVKE installs after the node joins.
- One controller trusts one signer identity and issuer.

## Next steps

- [Create a workload cluster](../workload-clusters/create.md)
- [Manage node pools](../workload-clusters/node-pools.md)
- [Troubleshoot](troubleshoot.md)
