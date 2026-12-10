# NVKE Cluster API Bootstrap Provider

Scaffold for the Cluster API bootstrap provider (`v1beta2` contract).

## Enforced Quality Gates

- **No unit tests / envtest fixtures only:** `make test-policy` and
  `.github/workflows/cluster-service-controller-test-policy.yml` reject ordinary Go
  unit tests and unapproved Ginkgo specs. Add coverage as YAML fixtures under
  `controllers/testdata/`.
- **Deferred CAPI patch only:** the `deferredpatch` golangci-lint plugin
  rejects writes to reconciled CR types outside their deferred
  `patch.Helper.Patch` call in `Reconcile`.
- **Inline comment limit:** the `commentpolicy` golangci-lint plugin rejects
  inline comment blocks longer than 3 lines or 300 characters.

## Verification

```bash
make fmt
make vet
make lint-config lint
make test-policy
make test
make build
```
