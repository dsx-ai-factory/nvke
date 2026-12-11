# Deploy Path

A deploy path is a directory that lists the NVKE services in install order. It holds one `nvke-deploy.yaml` and one directory per item. An item is a Helm chart with its values, a set of plain manifests, or templates that render the site's secrets.

NVKE ships one deploy path, [`deploy/nico`](https://github.com/dsx-ai-factory/nvke/tree/main/deploy/nico). `deploy/nvke-deploy.sh install` applies it, rendered for the site spec and the NVKR release, as one step of the install. See [Run NVKE end to end on one machine](../get-started/local-site.md) for the list and its inputs.

The deploy path is the interface. The script is the reference way to apply it. An operator can apply the same items with their own tooling, or through GitOps. `deploy/nvke-deploy.sh install --dry-run` prints every kubectl and helm call the script would make, in order.

## Layout

```text
deploy/nico/
├── nvke-deploy.yaml              # the items, in install order
├── nvke-base-config/             # template: namespaces, the SPIRE CA chain, two Secrets
│   ├── 00-namespaces.yaml
│   ├── 20-nico-credentials.yaml.tmpl
│   ├── 35-dgxc-tenant-credentials.yaml.tmpl
│   ├── 40-oidc-upstream-ca.yaml
│   ├── 41-oidc-upstream-ca-certificate.yaml   # create-if-absent: first install only
│   └── 45-nktp-cluster.yaml.tmpl
├── spire-server-nodeport/        # manifest: a Service
│   └── spire-server-nodeport.yaml
├── capnico/                      # manifest: the CAPNICo provider, bound to its image
│   ├── capnico.yaml
│   └── release.yaml
├── nktp/                         # helm: a chart from this checkout
│   ├── release.yaml
│   └── values.yaml
├── temporal/                     # helm: a chart from a public repository
│   ├── release.yaml
│   ├── values.yaml
│   └── overlay.yaml
└── ...
```

Only the directories that `nvke-deploy.yaml` names are read. Other files at the root are ignored.

## The `nvke-deploy.yaml` File

```yaml
items:
  - {name: nvke-base-config, type: template}
  - {name: spire-tpm-pubhashes, type: manifest}
  - {name: spire-server-nodeport, type: manifest}
  - {name: spire-oidc-provider-nodeport, type: manifest}
  - {name: capnico, type: manifest}
  - {name: nktp, type: helm}
  - {name: postgresql, type: helm}
  - {name: spire-crds, type: helm}
  - {name: temporal, type: helm}
  - {name: spire, type: helm}
  - {name: controller, type: helm}
```

| Field | Required | Description |
|-------|----------|-------------|
| `name` | Yes | The item's directory under the deploy path. For a `helm` item, also the default NVKR artifact name of its chart. Letters, digits, `-`, `_` and inner dots. |
| `type` | Yes | `template`, `manifest` or `helm`. |

The list order is the install order. Items are applied one at a time, and a failed item stops the run. Nothing is auto-detected: an item that is not listed is not applied, and `nvkectl` and the executor's own parser both refuse an unknown type before anything is applied.

The script reads the item list and an item's `release.yaml` through `deploy/lib/nvke-deploy-items.py`; `nvkectl render deploy-path` reads them through `cli/internal/deploypath`. Both accept the grammar shown here.

## Item Types

### `template`: the site's secrets

A template item holds `.yaml.tmpl` files, and may hold plain `.yaml` files beside them. Each `.yaml.tmpl` is rendered with Go's [`text/template`](https://pkg.go.dev/text/template), the plain files are copied, and the result is applied as a manifest item. This is how the deploy path creates the Secrets the stack needs without committing a credential.

The template context is what the site spec, the stack config and the install's environment supply:

| Expression | Taken from |
|------------|------------|
| `.ClusterName` | `clusterName` |
| `.Nico.Endpoint`, `.Nico.OrgID`, `.Nico.APIName` | The stack config's `nico.endpoint`, `.orgID`, `.apiName` |
| `.Nico.Token` | `NVKECTL_NICO_TOKEN` |
| `.Tenant.User` | `NVKECTL_NODE_USER` |
| `.Tenant.Password` | `NVKECTL_NODE_PASSWORD` |

A template that names another field is refused, and so is an empty value: it would render an empty credential. A value that holds a quote, a backslash or a control character is refused too, because every value lands inside a quoted YAML scalar.

`deploy/nico/nvke-base-config/20-nico-credentials.yaml.tmpl` renders the Secret CAPNICo reads:

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: nico-credentials
  namespace: capnico-system
type: Opaque
stringData:
  endpoint: "{{ .Nico.Endpoint }}"
  orgID: "{{ .Nico.OrgID }}"
  token: "{{ .Nico.Token }}"
  apiName: "{{ .Nico.APIName }}"
```

Files are applied in name order. Use numeric prefixes (`00-`, `20-`, `40-`) so that namespaces exist before anything lands in them.

Without a site spec, `install --config <file>` renders the templates from a JSON document with the same field names. The e2e lanes do this; a site install does not need it.

### `manifest`: plain Kubernetes manifests

A manifest item holds `.yaml` files. Each one is applied with `kubectl apply --server-side`, in name order.

A manifest item may carry a `release.yaml` that binds the image its YAML runs to an NVKR artifact. `deploy/nico/capnico/release.yaml`:

```yaml
image: ghcr.io/dsx-ai-factory/cluster-api-provider-nico/controller:v0.3.0-rc.1
artifact: capnico-controller
```

`image` is the repository and tag the committed YAML names. `artifact` is the NVKR output that publishes it. A render against a release writes a `kustomization.yaml` that repoints the image to the artifact's repository and digest, and the script applies the kustomization instead of the files. `release.yaml` itself is never applied.

#### `create-if-absent`: a file applied on a first install only

A `.yaml` file may declare that it is applied only when the object it creates is not in the cluster yet, with a comment anywhere in the file:

```yaml
# nvke-deploy: create-if-absent <kind>:<name>:<namespace>
```

Before applying that file, the script reads that object. If it exists, the file is skipped and a line says so; if it does not, the file is applied as usual. The probe is a read, so it runs under `--dry-run` too and a dry run describes the install that would happen. A probe that fails for any reason other than `NotFound` stops the install rather than read an unanswered API server as "absent" — under `--dry-run`, where there may be no cluster, it is reported instead.

This is for the few objects whose identity a site persists and cannot re-derive, not for ordinary drift, which still belongs under apply. There is one today: `41-oidc-upstream-ca-certificate.yaml` holds the OIDC upstream CA, whose certificate every tenant of the site has embedded as a trust anchor. Any change to its spec would make cert-manager re-issue the CA under a new key, and the leaf it then signs for the OIDC discovery provider would no longer chain to the certificate the tenants trust. So a site keeps the CA it was installed with — the launch rename moved its subject to NVKE, and only a site installed after that gets the new one.

**The gate is the executor's, not the manifest's.** `kubectl apply -f` on that file, a GitOps controller syncing the directory, or any other tool that does not read the directive will apply the Certificate and re-issue the CA. An executor other than `nvke-deploy.sh` has to enforce the gate itself — see [Applying It Another Way](#applying-it-another-way).

A file carrying the directive must be the only place that object is created, and the object named should be the one that holds the state, not the one that declares it: the CA is gated on its `Secret`, which holds the key material, not on the `Certificate`. Split such a file from the rest of its chain, so that the parts carrying no state — the two Issuers in `40-oidc-upstream-ca.yaml` — keep being applied every install.

An item rendered against a release applies through a `kustomization.yaml`, which is one apply of one stream and does not honour the directive. Only an item that binds an image to a release gets one, and none of those carries it.

### `helm`: one chart as one release

A helm item installs one chart as one Helm release. Its `release.yaml` names the chart, the release and the values:

```yaml
chart:
  name: temporal            # the chart's name
  version: "0.74.0"         # required for a repository chart; a path chart names none
  repository: https://go.temporal.io/helm-charts   # or path: ../../controller/deploy/charts/controller
  artifact: temporal        # NVKR artifact of the chart; default: the item name
  imageArtifact: cwe        # NVKR artifact of the image the chart runs, if any
  profilesArtifact: controller-profiles             # and of its profiles content image
  setFile:                  # <helm key>=<absolute path>, passed as --set-file
    - some.chart.key=/etc/nvke/some-file
release:
  name: temporal
  namespace: temporal
values:
  - values.yaml             # applied in order; later files win
  - overlay.yaml
requires:
  - {kind: certificate, name: oidc-provider-upstream-ca, namespace: spire-server, condition: Ready}
```

| Field | Description |
|-------|-------------|
| `chart.repository` or `chart.path` | Where the chart comes from. One of the two. A repository is an `https://` index or an `oci://` reference. A path is relative to the deploy path, so from `deploy/nico` a chart in this checkout is reachable as `../../controller/deploy/charts/controller`. |
| `chart.version` | Selects the chart in a repository. A path chart names no version: the chart at the path carries its own. |
| `chart.artifact`, `chart.imageArtifact`, `chart.profilesArtifact` | Bind the item to an NVKR release by NVKR's output names: the chart, the image the chart runs, and its profiles content image. |
| `chart.setFile` | Files the operator holds, passed to helm as `--set-file`. The deploy path carries the path, never the content. |
| `release.name`, `release.namespace` | The Helm release. The namespace must already exist; `nvke-base-config` creates the ones `deploy/nico` uses. |
| `values` | Values files in the item directory, applied in order. A render appends `site-values.yaml`, and `release-images.yaml` when the release carries the item's images. `install --values-for <item>=<file>` adds a file after those. |
| `requires` | Objects that must exist and reach a condition before the chart installs. `helm --wait` waits on workloads only, so a Certificate issued by an earlier item is declared here and waited on with `kubectl wait`. |

The install runs `helm upgrade --install --wait` for each item, with the item's namespace and values, and retries a chart download that is refused with a 429, a 5xx or a 6xx: up to four tries, with waits of 5, 20 and 60 seconds. With a release, the release decides the version of every chart it carries, and a `release.yaml` that pins another version gets a warning. The pin decides only for a chart the release lacks.

## Rendering for a Site and a Release

The committed deploy path is site-independent and names no digest. `nvkectl render deploy-path` writes a copy resolved for the site spec, the release, or both. The committed files are copied, never edited. The copy has:

- `site-values.yaml` in every item that takes a site value, appended to its `values`: the trust domain, the management VIP, the node architecture's TPM plugin checksum, the controller and profiles images, and the name of the Secret each chart reads its credential from. No values file carries a credential. [`deploy/nico/README.md`](https://github.com/dsx-ai-factory/nvke/blob/main/deploy/nico/README.md#per-site-values) lists them.
- `site-credentials/secrets.yaml`, a manifest item the render adds right after the first item, once the namespaces exist: the `nvke-database` Secret in the postgresql, temporal and controller items' namespaces, with the database password and the controller's connection string, and `spire-upstream-ca` in the spire item's namespace when the site uses a CA.
- Each template item rendered, as a manifest item.
- `charts/<item>/` holding the chart archive pulled by digest, for every chart the release carries; the item's `chart.path` points at it. A chart the release lacks stays as committed.
- `release-images.yaml` in every helm item whose image artifacts the release carries; `kustomization.yaml` in every manifest item bound to an image artifact.
- At the root: `images.txt`, the images the result runs; `nvkr-release.json`, a copy of the release; and, with the default `--credentials rendered`, a `.gitignore` that ignores the tree.

With the default `--credentials rendered` the copy holds the site's credentials. It is written readable by its owner only, and the render refuses an output under a shared temp directory. `nvke-deploy.sh` renders into a scratch directory under `NVKE_STATE_DIR` (default `$XDG_STATE_HOME/nvke`) and removes it when it exits, so no rendered credential is left behind. To read a render, run the command yourself:

```bash
nvkectl render deploy-path --deploy-path deploy/nico --sitespec sitespec.yaml --stack-config stack-config.json \
  --arch linux/arm64 --release release.json --out ~/.local/state/nvke/renders/my-site
```

For a tree that lives in a repository, add `--credentials external` to that command. The render then reads no credential variable and no CA file, writes no Secret and no `.gitignore`, and writes no path of this machine: a chart the release does not carry keeps its committed `chart.path`, which resolves from where the tree is installed, so render with `--release` to put every chart in the tree. It ends by listing the Secrets the cluster has to hold: namespace, name, keys and, when it is not `Opaque`, the type. The Secrets' namespaces are created by the first item, `nvke-base-config`, so your secret store delivers each Secret after that item and before the item that reads it, not before the install starts. The charts name the same Secrets either way. `nvke-deploy.sh` has no such option: it always renders with the credentials and removes the tree.

`nvke-deploy.sh install --values-for ITEM=FILE` layers a file over an item's values. One key cannot be set that way: the controller reads its database connection string from the `nvke-database` Secret, which the render builds from the `appDb` values of the deploy path, so a file that sets `appDb` would be ignored. The executor refuses it before it applies anything. Change `appDb` in the deploy path, in `deploy/nico/controller/overlay.yaml`, and run the install again.

## Applying It Another Way

Every item is a Helm chart with values, or plain YAML, so another tool can deliver the same items. What the script does beyond `helm` and `kubectl apply` is small and listed here, so another executor can do the same:

1. Apply the items in list order; stop at the first failure.
2. Render the template items first. Under GitOps, the Secrets they and the `site-credentials` item produce come from your secret store instead; `--credentials external` lists them. Each must exist in its namespace after `nvke-base-config` has created it and before the first item that reads it: in a sync-wave setup, a wave between the two.
3. Wait for each `requires` entry before its chart. In GitOps that is a sync-wave boundary or a health check on the object.
4. With a local NVKR Run (`--nvkr-run-dir`), import the images listed in `images.txt` into the node's containerd before the first item.
5. Honour `create-if-absent`. A file carrying that directive is applied only when the object it names is not in the cluster; applying it to a site that has one re-creates that object. For `41-oidc-upstream-ca-certificate.yaml` that means re-issuing the OIDC upstream CA under a new key, which invalidates the trust anchor every tenant of the site has embedded. Under GitOps, exclude that file from an existing site's sync, or make its sync conditional on `secret/oidc-provider-upstream-ca` being absent from `spire-server`; a tool that cannot express either must not deliver the file to a site that already has a CA. Do not let a failed read of the cluster stand in for "absent".

A GitOps tool maps these onto sync waves and a secret store; `nvkectl render deploy-path` writes the per-site values and the rendered template items it delivers. The steps around the deploy path, such as `clusterctl init` and the SPIRE exec-auth patch, are in the same guide and stay imperative.

## Adding an Item

1. Create a directory under the deploy path, named for the item.
2. Add its files: a `release.yaml` and values for a helm item, `.yaml` files for a manifest item, `.yaml.tmpl` files for a template item.
3. Add an entry to `nvke-deploy.yaml` at the position the install order needs. An item that creates a monitor goes after `nktp`, which installs the monitoring CRDs; an item that needs a namespace goes after `nvke-base-config`.
4. Run `hack/deploy-lists-check.sh`, which checks that every listed item has a directory.
