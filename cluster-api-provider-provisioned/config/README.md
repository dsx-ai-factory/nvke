# Provisioned Cluster API infrastructure provider chart

Install the provider after cert-manager, Cluster API core and the kubeadm
bootstrap and control-plane providers are ready. Use one release per cluster.
The chart uses fixed cluster-scoped RBAC and CRD names.

```sh
helm upgrade --install provisioned-provider ./cluster-api-provider-provisioned/config \
  --namespace provisioned-system --create-namespace --wait \
  --set-string manager.image.repository=registry.example/cluster-api-provider-provisioned \
  --set-string manager.image.tag=v0.1.0
```

Use a repository and tag for an explicit development image, or set a repository
and digest from release inventory. The default image is the local-build
placeholder from the Kustomize configuration.

| Value | Description |
| --- | --- |
| `manager.image.repository` | Image repository with registry and without a tag or digest. |
| `manager.image.digest` | Optional `sha256:<64 lowercase hexadecimal characters>`. When set, Helm renders `repository@digest`. |
| `manager.image.tag` | Tag used when no digest is set. Defaults to `latest`. |
| `manager.image.pullPolicy` | Kubernetes image pull policy. Defaults to `IfNotPresent`. |
| `manager.imagePullSecrets` | Entries of the form `{name: registry-pull}` referencing existing Secrets in the release namespace. |

The chart uses the release namespace for the manager, service account and
namespaced RBAC. It includes the four CRDs and updates them on Helm upgrade.
Helm retains the CRDs and their custom resources on uninstall. Install into a
fresh seed, or migrate ownership separately before switching an existing
Kustomize installation to Helm.

The chart packages directly from this directory with
`helm package cluster-api-provider-provisioned/config`. It reads the same
manager, RBAC and generated CRD files as Kustomize. Run
`make -C cluster-api-provider-provisioned chart-check` to lint the source chart
and compare the packaged render with the existing bootstrap manifests.
