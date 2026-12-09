# Source-chart Helmfile smoke test

This opt-in test uses a disposable Kind cluster to install the NVKE PostgreSQL
and provisioned-provider charts through Helmfile. It runs two syncs and checks
that PostgreSQL accepts a TCP connection, the provider's CRDs and manager are
ready, and the original PostgreSQL Secret survives. The test creates an
isolated kubeconfig and deletes the cluster when it exits.

## Run locally

Use Docker, Kind, kubectl, Helm, Helmfile, OpenSSL, GNU Make, and the
`clusterctl` version listed as `CAPI_VERSION` in
[`make/tool-versions.mk`](../../../make/tool-versions.mk). The script installs
that version of CAPI and the matching cert-manager pin. The local runtime
needs access to the public images and release assets for those dependencies
and PostgreSQL.

Until the chart PRs are merged, point `POSTGRES_SOURCE` and `PROVIDER_SOURCE`
at NVKE checkouts containing the chart changes. The initial tested inputs are
[`5ddd809d9` from #2637](https://github.com/dsx-ai-factory/nvke/pull/2637)
and [`3819428c2` from #2639](https://github.com/dsx-ai-factory/nvke/pull/2639),
respectively. Once both changes land, use the same NVKE checkout for both.

```sh
POSTGRES_SOURCE=/path/to/nvke-postgres-checkout
PROVIDER_SOURCE=/path/to/nvke-provider-checkout

docker build --tag docker.io/library/cluster-api-provider-provisioned:helmfile-smoke \
  -f "$PROVIDER_SOURCE/cluster-api-provider-provisioned/Dockerfile" "$PROVIDER_SOURCE"
make -C "$PROVIDER_SOURCE/cluster-api-provider-provisioned" chart-package

cli/e2e/helmfile-source-charts/run.sh \
  "$POSTGRES_SOURCE/controller/deploy/charts/postgresql" \
  "$PROVIDER_SOURCE/cluster-api-provider-provisioned/out/cluster-api-provider-provisioned-0.1.0.tgz"
```

On macOS, use `gmake` and set `MAKE=gmake` when running the script. Build the
manager image for the architecture of the Docker runtime Kind will use.
