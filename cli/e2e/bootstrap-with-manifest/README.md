# Provisioned seed Helmfile

This fixture installs a seed for pre-provisioned hosts. Helmfile owns cert-manager, Cluster API core, both kubeadm providers, the provisioned infrastructure provider, PostgreSQL, Temporal, SPIRE CRDs, SPIRE and the NVKE controller. The controller API is exposed on NodePort 30080.

A release producer can supply the files referenced by `helmfile.yaml` and archive the **contents** of that directory. The entrypoint is at the archive root. Chart archives and values travel with it. The fixture records the SHA-256 of every packaged chart in `charts.sha256` and checks them after extraction. The release names are the component names for install-time settings. Image selection belongs in the producer's chart values before packaging. When mapping the site's trust domain, set both `spire.global.spire.trustDomain` and `nvke-controller.spiffe.trustDomain` (release name followed by chart values path). The SPIRE registration for the controller service account derives its identity from that domain.

Before syncing, provision these Secrets using the same database credential. The seed values use the PostgreSQL user `postgres` and database `nvke-controller`.

| Namespace | Secret | Keys |
| --- | --- | --- |
| postgres | nvke-database | username, password |
| temporal | nvke-database | postgres-password |
| nvke-controller | nvke-database | database-connection-string |

## Running the smoke test

Use the Kind, clusterctl, Helm and Helmfile versions from `make/tool-versions.mk`, plus kubectl, Go, GNU Make, Docker, crane, ORAS, Cosign v3.1.3, jq, mikefarah/yq v4, OpenSSL and shasum. From the repository root run

```sh
provider=docker.io/library/cluster-api-provider-provisioned:helmfile-smoke
controller=docker.io/library/nvke-controller:helmfile-seed
docker build -t "$provider" -f cluster-api-provider-provisioned/Dockerfile .
docker build -t "$controller" -f controller/Dockerfile .
KIND_EXPERIMENTAL_PROVIDER=docker cli/e2e/bootstrap-with-manifest/helmfile-smoke.sh "$provider" "$controller"
```

On macOS use `MAKE=gmake`. For a render alone, run `./stage-seed.sh <new-directory> <provider-image:tag> <controller-image:tag>` from this directory, then `helmfile --file <new-directory>/helmfile.yaml template --skip-deps`. Staging uses the pinned upstream inputs and local charts. The smoke publishes the seed and a distinct one-chart management-plane fixture in a disposable loopback registry. It signs each single-layer artifact by manifest digest with a temporary Cosign key, prints both subjects and the public key fingerprint, and removes the producer trees. The consumer rejects a different key, verifies and stages both roles, then installs and retries on the same owned Kind seed. After each sync it checks all ten release revisions, readiness, Secret identities and the original database password over TCP. The provider and NVKE controller images are loaded from the host Docker image store.

## Internal bundle inputs

`cli/internal/bootstrap.WithInstalledSeed` takes the seed and optional management-plane repository/digest pairs, the operator's key policy and a caller-configured OCI store. The fixture uses artifact type `application/vnd.nvke.install.v1` with layer type `application/vnd.nvke.helmfile.v1+gzip`. A local archive requires explicit unsigned mode and its pinned archive digest. The diagnostics report an unverified install for that role. OCI inputs always require a valid signature.

`installmanifest.BundleSource.WithStagedBundles` verifies both roles before `seedinstall.WithSeed` receives the staged seed. Both roles use a single literal `helmfile.yaml`, `charts.sha256` in shasum format, local packages in `charts/` and optional YAML files in `values/`. The profile supports the defaults and release fields used by this fixture. Both gzip input (150 MiB) and expanded tar (256 MiB, 4,096 tar entries) are bounded. The ready callback can retry the seed sync or access the staged management plane. The owned cluster, kubeconfig and staged bundles live through that callback.
