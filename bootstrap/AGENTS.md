## Always read

- [README.md](README.md) -- scaffold overview and verification commands
- [Writing controller tests](docs/writing-tests.md) -- envtest fixture rules

## Rules

- Do not add Go unit tests; add YAML fixtures under `controllers/testdata/`.
- Mutate reconciled CRs in memory and persist only via deferred `patch.Helper.Patch` in `Reconcile`.
- Keep inline comment blocks to 3 lines and 300 characters or fewer.
