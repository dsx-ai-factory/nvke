# OpenBao for external PKI

The `openbao` provider runs an OpenBao dev server for external PKI work
([#2566](https://github.com/dsx-ai-factory/nvke/issues/2566)). It is off by
default; add it to the provider list in `controller/tilt_config.json`:

```json
{
  "providers": ["capi_core", "bgp-containers", "capd", "capd-reboot-controller", "openbao"]
}
```

It runs `openbao/openbao` at the version pinned in `make/tool-versions.mk`, in
`spire-server`. The server listens on HTTPS with a certificate from the
`nvke-oidc-upstream-ca` issuer, on NodePort `30446` at the site-controller VIP
and on `https://localhost:30446` through Tilt. Its root token is generated on
the first `tilt up` into the Secret `spire-server/openbao-root-token`; no token
is in the repository.

The `openbao-setup` resource then creates the namespace `nvke` and runs
[`deploy/setup-vault-pki.sh`](../../../deploy/setup-vault-pki.sh) in it, with the
OpenBao CLI from `hack/install-openbao.sh` as `vault`. The JWT auth mount
trusts the SPIRE OIDC discovery provider and the controller's SPIFFE ID, with
or without the `dsx-identity-exchange` provider: CAPD's node agents present
SPIRE JWT-SVIDs either way, and the mount trusts one issuer. It writes to
`controller/.local/openbao/`:

| File | Contents |
|---|---|
| `addr` | OpenBao's address at the site-controller VIP |
| `ca.crt` | The CA of OpenBao's and the JWKS endpoints' serving certificates |
| `root-issuer-id` | The ID of the root issuer `nvke-root` |
| `root-ca.crt` | The root certificate |
| `root-ca.sha384` | The SHA-384 of the root certificate's DER, in hex |

Dev mode keeps everything in memory. After the OpenBao pod restarts, trigger
`openbao-setup` again: it creates a new root, so the issuer ID and the
fingerprint change.

Nothing points the controller at this server yet.
