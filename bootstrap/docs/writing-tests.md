# Writing Controller Tests

Controller behavior in `bootstrap/` (`cmd/` and `controllers/`) is tested
exclusively through envtest YAML fixtures under `controllers/testdata/`. Do not
add ordinary Go unit tests or ad-hoc Ginkgo specs there; CI rejects them. CRD
OpenAPI and CEL schema validation tests live separately in
`api/v1alpha1/schema_test.go`.

- Use create, update, and delete case sets driven by YAML fixtures.
- Group cases only when their settled generation differs.
- Wait only for the case-set invariant (`observedGeneration`, expected
  generation, or deletion), and assert all fields and conditions in golden files.
- Run `make test-update` to regenerate goldens, and review the diff before
  committing.
- Use end-to-end tests for timing, watches, and cross-controller interactions.
