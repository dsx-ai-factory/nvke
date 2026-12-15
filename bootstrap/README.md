# NVKE Cluster API Bootstrap Provider

Cluster API bootstrap provider (`v1beta2` contract) for NVKE workers.

## Verification

```bash
make fmt
make vet
make lint-config lint
make test
make build
```

## Local Development with Tilt

`bootstrap/Tiltfile` registers as the `"nvke-bootstrap"` provider in
`controller/Tiltfile`. Add `"nvke-bootstrap"` alongside `"capi_core"` in
`controller/tilt_config.json`'s `providers` list and run Tilt from
`controller/`.
