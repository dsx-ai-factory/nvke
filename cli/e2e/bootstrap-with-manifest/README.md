# Provisioned seed Helmfile

This fixture installs a seed for pre-provisioned hosts. Helmfile owns cert-manager, Cluster API core, both kubeadm providers, the provisioned infrastructure provider, PostgreSQL, Temporal, SPIRE CRDs, SPIRE and the NVKE controller. The controller API is exposed on NodePort 30080.

A release producer can supply the files referenced by `helmfile.yaml` and archive the **contents** of that directory. The entrypoint is at the archive root. Chart archives and values travel with it. The fixture records the SHA-256 of every packaged chart in `charts.sha256`. The release names are the component names for install-time settings. Image selection belongs in the producer's chart values before packaging. When mapping the site's trust domain, set both `spire.global.spire.trustDomain` and `nvke-controller.spiffe.trustDomain` (release name followed by chart values path). The SPIRE registration for the controller service account derives its identity from that domain.

Before syncing, provision these Secrets using the same database credential. The seed values use the PostgreSQL user `postgres` and database `nvke-controller`.

| Namespace | Secret | Keys |
| --- | --- | --- |
| postgres | nvke-database | username, password |
| temporal | nvke-database | postgres-password |
| nvke-controller | nvke-database | database-connection-string |

## Running the smoke test

Use the Kind, clusterctl, Helm and Helmfile versions from `make/tool-versions.mk`, plus kubectl, Go, GNU Make, Docker, jq, mikefarah/yq v4, OpenSSL and shasum. From the repository root run

```sh
provider=docker.io/library/cluster-api-provider-provisioned:helmfile-smoke
controller=docker.io/library/nvke-controller:helmfile-seed
docker build -t "$provider" -f cluster-api-provider-provisioned/Dockerfile .
docker build -t "$controller" -f controller/Dockerfile .
KIND_EXPERIMENTAL_PROVIDER=docker cli/e2e/bootstrap-with-manifest/helmfile-smoke.sh "$provider" "$controller"
```

On macOS use `MAKE=gmake`. For a render alone, run `./stage-seed.sh <new-directory> <provider-image:tag> <controller-image:tag>` from this directory, then `helmfile --file <new-directory>/helmfile.yaml template --skip-deps`. Staging uses the pinned upstream inputs and local charts. The test archives this fixture, unpacks the archive with `cli/internal/helmfile.Unpack`, syncs it with `helmfile.Sync` and an explicit Kind kubeconfig, checks controller readiness, and syncs again. Release publication, digest and signer verification, and management-plane provisioning have separate integration paths.

## Bundle archive

`cli/internal/helmfile.Unpack` extracts a bundle archive and checks it before any sync. A bundle has a single literal `helmfile.yaml`, `charts.sha256` in shasum format, local packages in `charts/` and optional YAML files in `values/`. `helmfile.yaml` may set `helmDefaults.wait`, `helmDefaults.waitForJobs` and `helmDefaults.timeout`, and the release fields `name`, `namespace`, `chart`, `needs` and `values`. A release names its chart as `./charts/<name>.tgz`. Every chart and every values file in the bundle must be used by a release. Values must be literal. A vals reference (`ref+`) is rejected in inline values and in values files. `helmfile.yaml`, `charts.sha256` and each values file are limited to 1 MiB, the expanded files to 256 MiB and the archive to 4,096 entries.
