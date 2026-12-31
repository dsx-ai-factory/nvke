# Provisioned seed Helmfile smoke test

This fixture installs a seed for pre-provisioned hosts. Helmfile owns cert-manager, Cluster API core, both kubeadm providers, the provisioned infrastructure provider, PostgreSQL, Temporal, SPIRE CRDs, SPIRE and the NVKE controller. The controller API is exposed on NodePort 30080.

A release producer can supply the files referenced by `helmfile.yaml` and archive the **contents** of that directory. The entrypoint is at the archive root. Chart archives and values travel with it. The fixture records the SHA-256 of every packaged chart in `charts.sha256`. The release names are the component names for install-time settings. Image selection belongs in the producer's chart values before packaging. When mapping the site's trust domain, set both `spire.global.spire.trustDomain` and `nvke-controller.spiffe.trustDomain` (release name followed by chart values path). The SPIRE registration for the controller service account derives its identity from that domain.

Before the sync, the deploy creates these three Secrets with a database password that it generates for the cluster. A later deploy reuses them. The fixture uses the PostgreSQL user `postgres` and database `nvke-controller`. With an upstream CA, the deploy also writes the CA certificate and key to the last Secret. A bundle that uses it sets `spire-server.upstreamAuthority.disk.secret.create` to `false` and `spire-server.upstreamAuthority.disk.secret.data.bundle` to any text.

| Namespace | Secret | Keys |
| --- | --- | --- |
| postgres | nvke-database | username, password |
| temporal | nvke-database | postgres-password |
| nvke-controller | nvke-database | database-connection-string |
| spire-server | spiffe-upstream-ca | tls.crt, tls.key, bundle.crt |

## Install-time settings

`nvkectl bootstrap site -f management-plane.yaml` reads the install manifest that the document pins and applies the manifest's install-time settings to the unpacked bundle. For each release that a setting names, it writes `values/install-time-<release>.yaml` and adds that file as the last `values` entry of the release. A setting names a release of the bundle. A path that ends in `[name=NAME].value` sets one entry of a list and keeps the entries that the chart or the bundle already has. The seed bundle has a `provisioned` release for the provisioned provider, or a `capnico` release for NICo.

`cli/e2e/bootstrap/run.sh` runs this path with `NVKECTL_E2E_SEED_BUNDLE=1`. It stages this fixture as a local archive and writes the two documents.

## Running the smoke test

Use the Kind, clusterctl, Helm, Helmfile and Cosign versions from `make/tool-versions.mk`, plus kubectl, Go, GNU Make, Docker, crane, ORAS, jq, mikefarah/yq v4 and shasum. From the repository root run

```sh
provider=docker.io/library/cluster-api-provider-provisioned:helmfile-smoke
controller=docker.io/library/nvke-controller:helmfile-seed
docker build -t "$provider" -f cluster-api-provider-provisioned/Dockerfile .
docker build -t "$controller" -f controller/Dockerfile .
KIND_EXPERIMENTAL_PROVIDER=docker cli/e2e/bootstrap-with-manifest/helmfile-smoke.sh "$provider" "$controller"
```

On macOS use `MAKE=gmake`. For a render alone, run `./stage-seed.sh <new-directory> <provider-image:tag> <controller-image:tag>` from this directory, then `helmfile --file <new-directory>/helmfile.yaml template --skip-deps`. Staging uses the pinned upstream inputs and local charts.

The smoke publishes the staged seed as one signed bundle in a disposable loopback registry. It signs the manifest digest with a temporary Cosign key. It writes an install manifest that names the bundle by that digest, and the test reads the bundle from the manifest. It removes the staged files before the deploy.

The test rejects a bundle signed with another key before it creates the Kind cluster. With the trusted key, it loads the two local images into the cluster and deploys the bundle twice. After each deploy, `check-nvke-stack.sh` checks the ten Helm releases, the workloads, the controller's SPIRE entry and the database login. The second deploy must leave the database Secrets unchanged. The test deletes the cluster at the end.

## Bundle archive

The fixture uses artifact type `application/vnd.nvke.install.v1` with layer type `application/vnd.nvke.helmfile.v1+gzip`. A local archive requires explicit unsigned mode and its pinned archive digest. The diagnostics report an unverified install for that bundle. OCI inputs always require a valid signature.

A bundle uses a single literal `helmfile.yaml`, `charts.sha256` in shasum format, local packages in `charts/` and optional YAML files in `values/`. `helmfile.yaml` may set `helmDefaults.wait`, `helmDefaults.waitForJobs` and `helmDefaults.timeout`, and the release fields `name`, `namespace`, `chart`, `needs` and `values`. Every release sets `namespace`. A release names its chart as `./charts/<name>.tgz`. Every chart and every values file in the bundle must be used by a release. Values must be literal. A vals reference (`ref+`) is rejected in inline values and in values files. The gzip input is limited to 150 MiB. `helmfile.yaml`, `charts.sha256` and each values file are limited to 1 MiB, the expanded files to 256 MiB and the archive to 4,096 entries.
