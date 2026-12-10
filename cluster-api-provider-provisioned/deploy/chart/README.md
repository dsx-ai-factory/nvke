# Provisioned Cluster API infrastructure provider chart

Install the provider after cert-manager, Cluster API core and the kubeadm
bootstrap and control-plane providers are ready. Use one release per cluster.
The chart uses fixed cluster-scoped RBAC and CRD names. From the repository
root, build the chart package and use it as the chart reference in Helmfile
or install it with Helm:

```sh
make -C cluster-api-provider-provisioned chart-package
helm upgrade --install provisioned-provider \
  ./cluster-api-provider-provisioned/out/cluster-api-provider-provisioned-0.1.0.tgz \
  --namespace provisioned-system --create-namespace --wait \
  --set-string manager.image.repository=registry.example/cluster-api-provider-provisioned \
  --set-string manager.image.tag=v0.1.0
```

Set a tag for a development image or a digest for a release image. The default
image is the local-build placeholder from the Kustomize configuration.

| Value | Description |
| --- | --- |
| `manager.image.repository` | Image repository with registry and without a tag or digest. |
| `manager.image.digest` | Optional `sha256:<64 lowercase hexadecimal characters>`. When set, Helm renders `repository@digest`. |
| `manager.image.tag` | Required when no digest is set. |
| `manager.image.pullPolicy` | Kubernetes image pull policy. |
| `manager.imagePullSecrets` | Entries of the form `{name: registry-pull}` referencing existing Secrets in the release namespace. |

The chart uses the release namespace for the manager, service account and
namespaced RBAC. It includes the four CRDs and updates them on Helm upgrade.
Helm retains the CRDs and their custom resources on uninstall. Install into a
fresh seed, or migrate ownership separately before switching an existing
Kustomize installation to Helm.

`chart-package` stages the manager, RBAC and generated CRDs from `config/` into
the chart package. Set `CHART_OUTPUT_DIR` to choose the output directory. To
publish the archive, use `helm push <archive> oci://<registry>/<namespace>`.
Run `make -C cluster-api-provider-provisioned chart-check` to lint the staged
chart and compare its packaged render with the nvkectl bootstrap manifest.
Both Make targets require the Helm version pinned in `make/tool-versions.mk`.
