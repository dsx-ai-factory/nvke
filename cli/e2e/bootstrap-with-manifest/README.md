# Provisioned seed and management-plane Helmfile smoke test

This fixture installs a seed for pre-provisioned hosts. Helmfile owns cert-manager, Cluster API core, both kubeadm providers, the provisioned infrastructure provider, PostgreSQL, Temporal, SPIRE CRDs, SPIRE and the NVKE controller. The controller API is exposed on NodePort 30080.

A release producer can supply the files referenced by `helmfile.yaml` and archive the **contents** of that directory. The entrypoint is at the archive root. Chart archives and values travel with it. The fixture records the SHA-256 of every packaged chart in `charts.sha256`. The release names are the component names for install-time settings. Image selection belongs in the producer's chart values before packaging. When mapping the site's trust domain, set both `spire.global.spire.trustDomain` and `nvke-controller.spiffe.trustDomain` (release name followed by chart values path). The SPIRE registration for the controller service account derives its identity from that domain.

Only one deploy can run on a target cluster at a time. It acquires the `kube-system/nvke-stack-install` Lease before preparing credentials and releases it after Helmfile stops. The target kubeconfig needs permission to get, create, update and delete Leases in `kube-system`. A second deploy that finds an active Lease exits immediately. A later retry reuses the existing database credentials.

The holder renews the one-minute Lease every ten seconds. If it loses ownership or cannot renew for thirty seconds, it cancels the sync. After a crash, a deploy that finds an expired Lease observes it for one more Lease duration before taking it over. This check protects a live holder when operator clocks differ.

Before the sync, the deploy creates these three Secrets on the cluster with a database password that it generates for that cluster. A later deploy reuses them. The fixture uses the PostgreSQL user `postgres` and database `nvke-controller`.

| Namespace | Secret | Keys |
| --- | --- | --- |
| postgres | nvke-database | username, password |
| temporal | nvke-database | postgres-password |
| nvke-controller | nvke-database | database-connection-string |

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

The smoke publishes the staged seed and the management-plane fixture as two signed bundles in a disposable loopback registry. The management-plane fixture has its own SPIRE trust domain and cluster name. The smoke signs each manifest digest with a temporary Cosign key. It writes an install manifest that names both bundles by digest, and the test reads the bundles from the manifest. It removes the staged files before the deploy.

The test rejects a bundle signed with another key before it creates a Kind cluster. With the trusted key, it loads the two local images into the seed cluster and deploys the seed bundle twice. After each deploy, `check-nvke-stack.sh` checks the ten Helm releases, the workloads, the controller's SPIRE entry and the database login. The second deploy must leave the database Secrets unchanged.

The test then creates a second Kind cluster and deploys the management-plane bundle on it. `check-nvke-stack.sh` checks that cluster too. Its database password must differ from the seed's. The test then fetches the bundles again and deploys the management-plane bundle on the existing cluster. The test deletes both clusters at the end. Allow capacity for two Kind control planes.

## Bundle archive

The fixture uses artifact type `application/vnd.nvke.install.v1` with layer type `application/vnd.nvke.helmfile.v1+gzip`. A local archive requires explicit unsigned mode and its pinned archive digest. The diagnostics report an unverified install for that bundle. OCI inputs always require a valid signature.

Both bundles use a single literal `helmfile.yaml`, `charts.sha256` in shasum format, local packages in `charts/` and optional YAML files in `values/`. `helmfile.yaml` may set `helmDefaults.wait`, `helmDefaults.waitForJobs` and `helmDefaults.timeout`, and the release fields `name`, `namespace`, `chart`, `needs` and `values`. Every release sets `namespace`. A release names its chart as `./charts/<name>.tgz`. Every chart and every values file in the bundle must be used by a release. Values must be literal. A vals reference (`ref+`) is rejected in inline values and in values files. The gzip input is limited to 150 MiB. `helmfile.yaml`, `charts.sha256` and each values file are limited to 1 MiB, the expanded files to 256 MiB and the archive to 4,096 entries.
