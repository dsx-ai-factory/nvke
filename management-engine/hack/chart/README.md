# Chart packaging extensions

`make chart` runs the pinned Kubebuilder Helm plugin in fresh staging and then
packages these extensions. Workload templates, values and state assets in
`chart/` are generated output; `chart/Chart.yaml` is maintained
package metadata.

- Change runtime manifests under `config/manager` or `config/dev/*-api.yaml`,
  and permission rules under `config/rbac`, `config/dev` or the Go RBAC markers. Generation carries those
  changes into Helm; do not edit the generated Deployment or repeat its defaults.
- Change chart-only installation behavior in `templates/`, `values.json` and
  `values.schema.json` here. These define component switches, target namespaces,
  connection references and the identities that state RBAC binds.
- `../chartgen` applies checked hooks to the plugin output for those choices.
  The manager and each API are generated in separate fresh plugin staging runs.
  API adapters scope native manager values to each API and add connection,
  identity and probe-value hooks. Defaults remain generated from source manifests.
  An unexpected hook shape fails generation, so a plugin upgrade requires review instead of silently dropping behavior.

The plugin preserves existing values by default. Fresh staging regenerates
runtime defaults before adding `values.json`, so source changes remain visible.
Source volumes are already present in the generated template; their duplicated
plugin extra-volume defaults are cleared before site additions are applied.
State schemas and RBAC are packaged from canonical files, with one maintained
copy of each definition.

Run `make chart-check chart-assets-check` to verify generation and installation
modes. `chart-check` also uses isolated envtest API servers to verify rendered
RBAC permissions and admission enforcement. Identity-specific policies use the
same subjects as RBAC bindings. The propagation test changes source resources, an environment variable,
a probe, a volume, `envFrom` and a permission, then verifies the final Helm
rendering for the manager and both APIs. Source connection flags are replaced by
named chart settings, so Kustomize-specific endpoints and paths do not become duplicate Helm arguments.

Created with AI assistance
