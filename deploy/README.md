# deploy

Installs the NVKE management plane onto a site cluster that `nvkectl bootstrap site` left behind: Postgres, Temporal, SPIRE, the infrastructure provider, NKTP and the NVKE controller. Two scenarios, one deploy path each: NVKE with CAPNICo on a NICo site ([`nico/`](nico/)), and NVKE with CAPLL on LaunchLayer ([`launchlayer/`](launchlayer/), whose README covers what differs).

Three scripts: `check-site.sh` reports what the site still needs, `nvke-deploy.sh` installs the deploy path, and `setup-vault-pki.sh` prepares a Vault or OpenBao namespace for external PKI ([setup-vault-pki.sh](#setup-vault-pkish)). `nvke-deploy-local.sh` wraps `nvke-deploy.sh` for the local site of [Run NVKE end to end on one machine](../docs/get-started/local-site.md): the lab StorageClass before, the inputs from the environment, the SPIRE exec-auth patch after. Read them before you run them.

[`charts/`](charts/) is a second way in, with `helm` alone and none of these scripts: `nvke-nico-stack` installs NVKE and NICo and what they run on in one release, and its five component charts — a default StorageClass, SPIRE, the NVKE controller, NICo's prerequisites and NICo — each install on their own as well, in that order, for the sequenced path `nvkectl` drives. The umbrella needs a NICo chart whose migration Job is not a Helm hook ([infra-controller#8270](https://github.com/dsx-ai-factory/infra-controller/pull/8270)); against an older one, install the component charts in sequence. CAPNICo is not among them: it is a Cluster API provider, so `clusterctl init --infrastructure nico` installs it. It renders no per-site values, pins nothing to a release digest and imports no images, so it does not replace the deploy path — use it for a development cluster, or where a GitOps tool already drives Helm. It is also the only path here that installs NICo itself, not just CAPNICo, the Cluster API provider for it.

## Inputs

| Input | From | Says |
|---|---|---|
| The site spec | `nvkectl generate sitespec`, the file the bootstrap ran with | What the bootstrap built and the stack must agree with: the site name, the control-plane VIP and the SPIRE trust domain. The install reads it and changes nothing in it. [docs/sitespec.md](../cli/docs/sitespec.md) |
| The stack config, `stack-config.json` | [`examples/stack-config.json`](examples/stack-config.json), copied and filled in | What only the stack needs: the NICo API, and optionally image overrides and a mirror. See [The stack config](#the-stack-config) |
| The release description | `nvkr release export --reference <repo@digest>` | Which published artifacts to use, each by OCI reference and digest: `nvkr.dev/release-description/v1` JSON. It describes the release and verifies nothing; run `nvkr release verify` on the same reference first. Optional; without it the charts come from this checkout and the public repositories, and the stack config names the images |
| The deploy path, [`nico/`](nico/) or [`launchlayer/`](launchlayer/) | This checkout | What to install and in which order. `nvke-deploy.yaml` lists the items; each item directory holds its chart pin (`release.yaml`), values and overlay, or its manifests. [deploy-repository.md](../docs/site-bootstrap/deploy-repository.md) |

The install reads the NICo token, the node login and the database password from `NVKECTL_NICO_TOKEN`, `NVKECTL_NODE_USER`, `NVKECTL_NODE_PASSWORD` and `NVKECTL_DATABASE_PASSWORD`, and the SPIRE CA from the files `NVKECTL_SPIRE_CA_CERT_FILE` and `NVKECTL_SPIRE_CA_KEY_FILE` name, which a site spec with `spire.upstreamCA: true` requires. The render writes them into Secrets (`nvke-database`, `spire-upstream-ca`, the template items') that the charts read by name; no values file carries a credential. The nodes' CPU architecture is in no file: both scripts read it from the cluster's `kubernetes.io/arch` node labels, and the executor passes it to the render, which selects the release artifacts and the SPIRE TPM attestor checksum for it. `nvkectl` reads the deploy path and renders it for the site and against the release into a private scratch directory under `$XDG_STATE_HOME/nvke/renders` (`~/.local/state/nvke/renders`); the script removes it when it exits.

## Run

[Run NVKE end to end on one machine](../docs/get-started/local-site.md) gives
the install in order with what each command does. `nvke-deploy-local.sh` is
the entry point; it calls `nvke-deploy.sh` with the inputs from the
environment.

```bash
clusterctl init --kubeconfig local-site.kubeconfig --core cluster-api:<v> --bootstrap kubeadm:<v> --control-plane kubeadm:<v> --wait-providers
"$NVKE_REPO"/deploy/nvke-deploy-local.sh install
kubectl --kubeconfig local-site.kubeconfig apply -f nvke-api-clients.yaml   # the NetworkPolicy admitting your client networks
nvkectl config set-site --name <site> --url http://<ADDRESS>:30080 --kubeconfig local-site.kubeconfig
nvkectl create machineimage -f machineimage.yaml && nvkectl create clusterrelease -f clusterrelease.yaml && nvkectl create nodepoolrelease -f nodepoolrelease.yaml
```

The two scripts below are the reference documentation for `check-site.sh` and
`nvke-deploy.sh`, which `nvke-deploy-local.sh` wraps.

## The stack config

One JSON object, the keys of [`examples/stack-config.json`](examples/stack-config.json) and no others: an unknown, duplicate or differently cased key is refused, as is a value that is still a `REPLACE_*` placeholder. Copy the example, fill it in, and keep it with the site spec; it holds no secret. `nvkectl inspect stack-config stack-config.json` (internal; both scripts run it) reports every problem at once as `<key>: <problem>`, and checks the `NVKECTL_*` credentials with it.

| Key | Required | Value |
|---|---|---|
| `nico.endpoint` | yes | The NICo API base URL CAPNICo calls, `http` or `https`, with no user or password |
| `nico.orgID` | yes | The NICo organization ID |
| `nico.apiName` | yes | The API name in the NICo API path, for example `forge` |
| `images.controller` | no | Overrides the controller image, as `repository:tag` or `repository@sha256:<digest>`; defaults to the release's `cwe` artifact, or without a release to the overlay's pinned image |
| `images.profiles` | no | Overrides the profile content image; defaults to the release's `controller-profiles` artifact. Required without a release: `deploy/nico` enables the image without naming it |
| `mirror` | no | A registry the external images are pulled from instead of their upstream registries, as `host[:port][/prefix]`, no scheme |

## check-site.sh

One line per finding, PASS, WARN, SKIP or FAIL with the fix, and a non-zero exit on any FAIL. It changes nothing. It starts with an `INFO  inputs:` line naming the site spec and stack config it pairs, by absolute path, with the site name and the NICo endpoint and org, so a wrong file is seen before anything is checked. When everything passes it prints the commands that remain, `clusterctl init` when Cluster API is not installed yet and `nvke-deploy.sh install`, with the given paths.

| Finding | What it checks |
|---|---|
| tools | `kubectl`, `helm`, `clusterctl`, `curl`, `python3` on `PATH`; `helm` at the pin in `make/tool-versions.mk`; `nvkectl` (`NVKECTL`, else `PATH`) |
| checkout | `deploy/nico/nvke-deploy.yaml` and the controller and NKTP charts, which the executor installs from the tree |
| Cluster API | `CAPI_VERSION` from `make/tool-versions.mk`; `clusterctl` at that version; not installed yet, installed at that version with its kubeadm providers, or a FAIL: another version, a digest-only image, or a core without the kubeadm providers |
| site spec | `nvkectl validate sitespec` passes |
| stack config | `nvkectl inspect stack-config` accepts the file and finds the `NVKECTL_*` credentials: strict JSON, no placeholder, every required value set and well-formed, every variable set. A FAIL carries the first `<key>: <problem>` |
| release | `--release` parses and names its reference and declared qualification; `--nvkr-run-dir` exists |
| cluster | the API answers with `--kubeconfig`; an odd node count; every node carries `kubernetes.io/arch` and all report one architecture; no control-plane `NoSchedule` taint; exactly one default StorageClass |
| egress | a fixed list of endpoints answers within 10s: `ghcr.io`, `github.com`, the NKTP chart indexes, `quay.io`, `registry.k8s.io` (WARN) |
| disk | at least 10 GB free under the state directory (WARN) |

`--diagnostics` with `--kubeconfig` instead writes nodes, pods, events, helm releases and the controller logs under `NVKE_STATE_DIR/diagnostics` and exits 0; run it after a failed step.

## nvke-deploy.sh

```bash
deploy/nvke-deploy.sh install --deploy-path DIR [--sitespec FILE --stack-config FILE [--arch linux/ARCH]] [--release FILE] [--nvkr-run-dir DIR] \
  [--config bootstrap-config.json] [--values-for ITEM=FILE]... [--kubeconfig PATH] [--timeout 15m] [--dry-run] [-- helm args]
```

The executor: it walks `nvke-deploy.yaml` and applies the items in list order. With `--sitespec` and `--stack-config`, or `--release`, it first renders the deploy path for the site and against the release into a private scratch directory under `NVKE_STATE_DIR`, installs from there and removes it when it exits, so no rendered credential is left behind. `--sitespec` and `--stack-config` go together, and `--release` needs both. Before the render it logs the same `inputs:` line as the check, reads the nodes' architecture from the cluster and passes it to the render as `--arch`; `--arch linux/amd64` or `--arch linux/arm64` on the executor stands in for the read. No nodes, a node without the `kubernetes.io/arch` label, two architectures or an unreachable API stop the install; a `--dry-run` with an unreachable API renders for this machine's architecture and says so. `--dry-run` prints every kubectl and helm argv instead. The e2e lanes install `controller/deploy/capd-e2e` and `capnico-e2e` with it, and `controller/hack/ci/kind-stack-from-release.sh` brings `deploy/nico` up on a kind node from a release through steps 1 to 4 of that list.

| Type | What happens |
|---|---|
| `manifest` | every `.yaml` in the item directory, `kubectl apply --server-side`, in name order; a rendered `kustomization.yaml` is applied through `kubectl kustomize` |
| `template` | rendered for the site by `nvkectl render`; with `--config`, rendered by `deploy/lib/render-template.py` against that BootstrapConfig JSON into a temporary directory, then applied like a manifest item |
| `helm` | one chart, one release, `helm upgrade --install --wait`; `release.yaml` names the chart, version, source, release name, namespace, values files, `setFile` entries and `requires` preconditions |

A chart comes from `chart.path` (a checkout directory, `helm dependency build` first, or the archive a render put under `charts/`), else `chart.repository` at `chart.version`. Values apply in order: the item's own files, then the files a render adds (`site-values.yaml`, and `release-images.yaml` when the release carries the item's images), then every `--values-for`. `images.txt` in a rendered tree names the OCI layouts to import into the node's containerd before anything is applied; `CTR` names the import command (`sudo ctr`, or `docker exec -i <node> ctr` for a kind node).

## Environment

| Variable | Default | Purpose |
|---|---|---|
| `NVKECTL` | `nvkectl` on `PATH` | The binary that reads the deploy path and renders. `make -C cli build` writes `cli/bin/nvkectl` |
| `NVKE_STATE_DIR` | `$XDG_STATE_HOME/nvke` | Render scratch and diagnostics. Never a shared temp directory |
| `CTR` | `ctr` | The containerd import command for `images.txt` |
| `PHASE_TIMEOUT`, `--timeout` | `15m` | `helm --wait` timeout per release |
| `REQUIRE_TIMEOUT` | `180s` | `kubectl wait` and rollout timeout |
| `CAPI_VERSION` | `make/tool-versions.mk` | The Cluster API version `check-site.sh` expects and prints the `clusterctl init` for |
| `CONTROLLER_NAMESPACE` | `nvke-controller` | Where `check-site.sh --diagnostics` reads the controller logs |

## setup-vault-pki.sh

```bash
read -rs VAULT_TOKEN && export VAULT_TOKEN   # typed without echo, kept out of shell history
export VAULT_ADDR=https://vault.example.test:8200
vault namespace create nvke                  # once; the namespace NVKE gets to itself
VAULT_NAMESPACE=nvke \
  deploy/setup-vault-pki.sh --jwks-url URL --jwt-bound-issuer ISSUER --jwt-subject-for-nvke-controller ID [--jwks-ca-file FILE]
unset VAULT_TOKEN
```

Run once by an operator with an admin token. It prepares a Vault or OpenBao namespace so the controller can give each cluster's control-plane node agents their own login role and policy there. The controller chart's `pki` values describe the namespace. While it provisions a cluster that uses external PKI, the controller logs in as `nvke-controller` and writes the cluster's ACL policy and login role, both `nvke-cluster-<cluster-uuid>`; it deletes both when the cluster is torn down. A cluster asks for it at creation with `certificateAuthorities: {signer: vault}`, which the controller refuses unless `pki.enabled` is set.

Requirements:

- The `vault` CLI, which reads `VAULT_ADDR`, `VAULT_TOKEN`, `VAULT_CACERT` and `VAULT_NAMESPACE` as usual (OpenBao's `bao` works, linked as `vault`).
- A server with namespaces: Vault Enterprise, HCP Vault, or OpenBao (the tests pin 2.7.2).
- A namespace dedicated to NVKE, created beforehand and named by `VAULT_NAMESPACE`, which the script requires. Vault cannot constrain the policies the controller writes, so a compromised controller can act anywhere in that namespace and its child namespaces.

In that namespace it creates the PKI mount `nvke-pki` with the root issuer `nvke-root` (EC P-384, 10 years, `max_path_length` 1), the JWT auth mount `nvke-jwt`, the controller's login role `nvke-controller` and its policy `nvke-controller-manage`. That policy names only the per-cluster `nvke-cluster-*` agent roles and policies. `--jwks-ca-file` is the CA for fetching the JWKS. Never add the root to a trust store.

Running it again creates whatever is missing, sets the PKI mount's `max_lease_ttl` to 10 years, and rewrites the JWT config, the policy and the role.

Then read back the two values that pin the root, with the same `VAULT_ADDR`, `VAULT_NAMESPACE` and a token that can read `nvke-pki`:

```bash
vault read -field=issuer_id nvke-pki/issuer/nvke-root    # pki.rootIssuerID
vault read -field=certificate nvke-pki/issuer/nvke-root |
  openssl x509 -outform der | openssl dgst -sha384 -r | cut -d' ' -f1    # pki.rootCertSHA384
```

The first is the issuer's ID, a UUID; the controller refuses the name `nvke-root`, which can be moved to another issuer. The second is the SHA-384 of the root certificate's DER, 96 hex characters, which every node checks each signed CA against. Set them in the controller chart with `pki.enabled: true`, `pki.vault.address` (`VAULT_ADDR`, https only), `pki.vault.namespace` (`VAULT_NAMESPACE`), and `pki.vault.caBundle` if Vault's certificate is not signed by a system root. `pki.vault.jwtAuthMount`, `pki.vault.pkiMount` and `pki.agentAudience` default to what the script creates. The controller logs in with a JWT-SVID for `pki.controllerLogin.audience` (default `nvke:pki:controller`) from its SPIFFE workload API, to the role `pki.controllerLogin.role` (default `nvke-controller`); `--jwt-subject-for-nvke-controller` must be the subject Vault sees. Set `pki.controllerLogin.exchangeURL` to a DSX Identity token-exchange URL when Vault trusts DSX Identity rather than SPIRE: the controller then exchanges the JWT-SVID there first. Set it exactly when `nodeAgent.tlsJwt.enabled` is true. The JWT auth mount trusts one issuer, so the controller's token must come from where the node agents' tokens come from; the controller refuses to start otherwise.

The test suite runs against OpenBao 2.7.2, pinned in `make/tool-versions.mk`. [`make -C deploy test`](#test) runs it through `make -C controller test-vault-pki`.

## Test

```bash
make -C deploy test   # builds nvkectl, renders deploy/nico for a site and against a fake Run, runs check-site.sh against stub tools and the executor in --dry-run, and the Vault PKI suite against a pinned OpenBao dev server (make -C controller test-vault-pki downloads and verifies the binary on first use)
```
