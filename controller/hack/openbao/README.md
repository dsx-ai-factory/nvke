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

The provider also turns on the controller's `pki` settings and points them at
this server: `pki.vault.address` is OpenBao at the site-controller VIP,
`pki.vault.namespace` is `nvke`, and `pki.vault.caBundle`, `pki.rootIssuerID` and
`pki.rootCertSHA384` are read with `--set-file` from `ca.crt`,
`root-issuer-id` and `root-ca.sha384` above. The controller logs in with its
SPIRE JWT-SVID, with or without the `dsx-identity-exchange` provider, and
`pki.controllerLogin.exchangeURL` stays empty. The node agents must log in with
SPIRE JWT-SVIDs too: with `dsx-imds-attestation` and `dsx-identity-exchange`
together, set `dsx_imds_tls_jwt` to `false`, or Tilt stops with an error. The `nvke-controller` resource waits for `openbao-setup`, and redeploys when
one of those three files changes; `openbao-setup` rewrites a file only when its
content changes. Clusters created with
`certificateAuthorities: {signer: vault}` then have their CAs signed by the
root in this server.

Dev mode keeps everything in memory. After the OpenBao pod restarts, trigger
`openbao-setup` again: it creates a new root, so the issuer ID and the
fingerprint change, and the controller is redeployed with them. A cluster
created under the old root keeps it, and that root is gone.

The e2e entries labelled `external-pki`, and the `external-pki-outage` spec,
need this provider; see [test/e2e/README.md](../../../test/e2e/README.md#external-pki).
