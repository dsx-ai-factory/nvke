# NVKR release export transport fixture

The YAML in `payload.yaml` is synthetic and has no NVKE schema dependency.
NVKR's [document artifact writer](https://github.com/dsx-ai-factory/nvkr/blob/c61ccca77d1f6005d45119071733d09087f1da13/pkg/nvkr/delivery/document_registry.go)
published those exact bytes to a disposable registry using the ADR-33 export
media type. The [ADR-33 envelope](https://github.com/dsx-ai-factory/nvkr/blob/c61ccca77d1f6005d45119071733d09087f1da13/docs/adr/0033-release-export.md)
contains the YAML layer and an OCI config with the same media type.

`manifest.json` and `config.json` preserve the registry response bytes.
Neither file should be reformatted because the descriptors bind the exact
bytes. The fixture demonstrates transport integrity. Verification of a
separate Sigstore proof is outside the fixture.
