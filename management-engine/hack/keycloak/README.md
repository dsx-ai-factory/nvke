# Lab Keycloak

Local OpenID Connect issuer for the cluster-service tenant and operator APIs. Lab only:
the admin password, client secret, and test user are committed on purpose.

The issuer hostname is `keycloak.nvke.test`, not `localhost`. Tokens always
carry `iss=http://keycloak.nvke.test:8180/realms/nvke`. Host scripts send that
name to `127.0.0.1`. Kind reaches it through CoreDNS and node `/etc/hosts` →
the container address on the `kind` Docker
network. Port 8180 avoids the NVKE controller's Tilt forward on `localhost:8080`. The admin
console still serves on `http://localhost:8180`.

HTTPS listens on port 8443 with a certificate `up.sh` writes under `.certs/`
(gitignored). The tenant API fetches keys from that URL and trusts the
certificate. The token issuer stays the HTTP URL.

## Run

Not started by Tilt itself. From the module directory, `make tilt-up` runs CAPD and `hack/keycloak/up.sh --ensure` before Tilt. `--ensure` leaves the container running when the contents of `realm/nvke-realm.json` are unchanged, then attaches the network, patches CoreDNS, and waits for discovery. A plain `./up.sh` always replaces the container. Bring Kind up first when starting this sidecar by hand.

```bash
# from controller/
make capd-up

# from this directory
./up.sh          # start Keycloak, attach to kind, patch node hosts + CoreDNS
./up.sh --ensure # keep a matching container, then wire DNS and wait
./up.sh --verify # also mint a password-grant token and probe from a Kind pod
./down.sh
```

`up.sh` defaults to Kind cluster `controller-capi` (context `kind-controller-capi`). Override
with `KIND_CLUSTER_NAME` / `KUBE_CONTEXT`. Re-run `./up.sh` after `kind create`
or `make capd-up` if Keycloak started first — it will then wire the cluster.
Re-run `./up.sh` after a realm edit so Keycloak imports the users.

When `./up.sh` replaces the certificate, restart both API processes after Tilt has applied the new `ca.crt`. Each API reads that file once at startup, and a Tilt restart does not roll the pods:

```sh
kubectl --context kind-controller-capi -n management-engine-system rollout restart \
  deployment/management-engine-tenant-api \
  deployment/management-engine-operator-api
```

## Identities

| | |
|---|---|
| Admin console | `http://localhost:8180` — `admin` / `admin` |
| Issuer | `http://keycloak.nvke.test:8180/realms/nvke` |
| JWKS | `https://keycloak.nvke.test:8443/realms/nvke/protocol/openid-connect/certs` |
| Audience | `https://nvke.tilt.local` |
| Public client | `nvke-cli` (authorization code, device grant, localhost redirects, password grant) |
| Static client | `nvke-static` / `nvke-static-lab-secret` (password and client-credentials grants) |

The user name, password, group, and Cedar role are the same word. Parent roles are in [tenant roles](../../config/auth/tenant/roles.json) and [operator roles](../../config/auth/operator/roles.json). The actions each role permits are in [tenant policies](../../config/auth/tenant/policies.cedar) and [operator policies](../../config/auth/operator/policies.cedar).

| User | API | Organization | Permissions |
|---|---|---|---|
| `cluster-viewer` | tenant `127.0.0.1:8082` | `nvke-dev-org` | Read clusters and catalog entries. [tenant policies](../../config/auth/tenant/policies.cedar) |
| `cluster-editor` | tenant `127.0.0.1:8082` | `nvke-dev-org` | Parents [`cluster-viewer`](../../config/auth/tenant/roles.json). Create, update, and delete clusters. [tenant policies](../../config/auth/tenant/policies.cedar) |
| `cluster-admin` | tenant `127.0.0.1:8082` | `nvke-dev-org` | Parents [`cluster-editor`](../../config/auth/tenant/roles.json). No permit of its own; those parent permits apply |
| `catalog-reader` | operator `127.0.0.1:8083` | `nvke-operator-org` | Read the catalog. [operator policies](../../config/auth/operator/policies.cedar) |
| `catalog-admin` | operator `127.0.0.1:8083` | `nvke-operator-org` | Parents [`catalog-reader`](../../config/auth/operator/roles.json). Create, update, and delete catalog entries. [operator policies](../../config/auth/operator/policies.cedar) |

Clusters for the tenant users land in `tenant-nvke-dev-org`.

```bash
./api.sh cluster-viewer GET /v1/clusters
./api.sh cluster-editor POST /v1/clusters --header 'Content-Type: application/json' --data-binary @cluster.json
./api.sh cluster-admin DELETE /v1/clusters/test-docker
./api.sh catalog-reader GET /v1/cluster-releases
./api.sh catalog-admin GET /v1/machine-images
./token.sh cluster-viewer
```
