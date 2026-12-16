# Provisioned seed and management-plane Helmfile smoke

This fixture installs a seed for pre-provisioned hosts. Helmfile owns cert-manager, Cluster API core, both kubeadm providers, the provisioned infrastructure provider, PostgreSQL, Temporal, SPIRE CRDs, SPIRE and the NVKE controller. The controller API is exposed on NodePort 30080.

A release producer can supply the files referenced by `helmfile.yaml` and archive the **contents** of that directory. The entrypoint is at the archive root. Chart archives and values travel with it. The fixture records the SHA-256 of every packaged chart in `charts.sha256`. The release names are the component names for install-time settings. Image selection belongs in the producer's chart values before packaging. When mapping the site's trust domain, set both `spire.global.spire.trustDomain` and `nvke-controller.spiffe.trustDomain` (release name followed by chart values path). The SPIRE registration for the controller service account derives its identity from that domain.

Only one deploy can run on a target cluster at a time. It acquires the `kube-system/nvke-stack-install` Lease before preparing credentials and releases it after Helmfile stops. The target kubeconfig needs permission to get, create, update and delete Leases in `kube-system`. A second deploy that finds an active Lease exits immediately. A later retry reuses the existing database credentials.

The holder renews the one-minute Lease every ten seconds. If it loses ownership or cannot renew for thirty seconds, it cancels the sync. After a crash, a deploy that finds an expired Lease observes it for one more Lease duration before taking it over. This check protects a live holder when operator clocks differ.

Before syncing each cluster, the deploy provisions these three namespace-local Secrets from a cluster-specific database credential. The fixture uses the PostgreSQL user `postgres` and database `nvke-controller`.

| Namespace | Secret | Keys |
| --- | --- | --- |
| postgres | nvke-database | username, password |
| temporal | nvke-database | postgres-password |
| nvke-controller | nvke-database | database-connection-string |

## Running the smoke test

Use the Kind, clusterctl, Helm, Helmfile and Cosign versions from `make/tool-versions.mk`, plus kubectl, Go, GNU Make, Docker, crane, ORAS, jq, mikefarah/yq v4, OpenSSL and shasum. From the repository root run

```sh
provider=docker.io/library/cluster-api-provider-provisioned:helmfile-smoke
controller=docker.io/library/nvke-controller:helmfile-seed
docker build -t "$provider" -f cluster-api-provider-provisioned/Dockerfile .
docker build -t "$controller" -f controller/Dockerfile .
KIND_EXPERIMENTAL_PROVIDER=docker cli/e2e/bootstrap-with-manifest/helmfile-smoke.sh "$provider" "$controller"
```

On macOS use `MAKE=gmake`. For a render alone, run `./stage-seed.sh <new-directory> <provider-image:tag> <controller-image:tag>` from this directory, then `helmfile --file <new-directory>/helmfile.yaml template --skip-deps`. Staging uses the pinned upstream inputs and local charts. The smoke publishes two ten-release bundles in a disposable loopback registry. The management-plane fixture has a separate SPIRE trust domain and cluster name. The producer signs each single-layer artifact by manifest digest with a temporary Cosign key, prints both subjects and the public key fingerprint, and removes its source trees before starting the consumer.

The smoke rejects a different signer before Kind creation. With the trusted key, it syncs the seed twice and checks the ten Helm revisions, workload readiness, controller SPIRE identity, Secret identities and database authentication over TCP. The provisioner creates a separate disposable Kind cluster and returns its kubeconfig. The bootstrap tears down the seed and deploys the verified management-plane bundle on the second cluster. The smoke checks that cluster's ten releases and SPIRE identity, verifies its independently generated database password, then fetches only the site bundle and syncs the existing cluster to revision 2 before deleting it. Both clusters load the provider and NVKE controller images from the host Docker image store. Allow capacity for a running seed and a second Kind control plane during the handoff.

## Internal bundle inputs

`cli/internal/bootstrap.SiteFromBundles` accepts a bundle descriptor for the seed and optionally for the management plane. Each descriptor names its deployment tool, repository and digest. `SiteFromBundles` also takes an `installmanifest.BundleFetcher`, which holds the operator's key policy and the OCI store, a `SeedConfig` and a site provisioning callback. The fixture uses artifact type `application/vnd.nvke.install.v1` with layer type `application/vnd.nvke.helmfile.v1+gzip`. A local archive requires explicit unsigned mode and its pinned archive digest. The diagnostics report an unverified install for that bundle. OCI inputs always require a valid signature.

Both bundles use a single literal `helmfile.yaml`, `charts.sha256` in shasum format, local packages in `charts/` and optional YAML files in `values/`. `helmfile.yaml` may set `helmDefaults.wait`, `helmDefaults.waitForJobs` and `helmDefaults.timeout`, and the release fields `name`, `namespace`, `chart`, `needs` and `values`. A release names its chart as `./charts/<name>.tgz`. Every chart and every values file in the bundle must be used by a release. Values must be literal. A vals reference (`ref+`) is rejected in inline values and in values files. The gzip input is limited to 150 MiB. `helmfile.yaml`, `charts.sha256` and each values file are limited to 1 MiB, the expanded files to 256 MiB and the archive to 4,096 entries.

| Package | Job |
| --- | --- |
| `installmanifest` | `BundleFetcher.WithFetchedBundles` downloads each selected bundle, checks its digest and signature, and unpacks every bundle before Kind creation. An unsupported deployment tool or a malformed descriptor fails before any download. The package lists the supported deployment tools, each with its bundle layer type, its unpack function and its deploy function. Helmfile is the only one. |
| `helmfile` | `Unpack` extracts the archive and checks the layout, `helmfile.yaml` and the chart digests. `Sync` runs `helmfile sync`. |
| `nvkedeploy` | `BundleDeployer.Deploy` takes the Lease, creates the missing database Secrets and runs the bundle's deployment tool on one cluster. |
| `bootstrap` | `SiteFromBundles` sequences the fetch, the seed, provisioning, seed teardown and the management-plane deploy. `WithSeed` owns the temporary Kind seed, its kubeconfig and its optional image loads. |

The provisioner returns the site kubeconfig while the seed is live. When a management-plane bundle is selected, its fetched files remain available through the site sync.

For an existing cluster, pass only the `installmanifest.ManagementPlaneBundle` descriptor to `WithFetchedBundles`. Inside its callback, set the fetched management-plane bundle and the existing cluster's kubeconfig on an `nvkedeploy.BundleDeployer` and call `Deploy`.
