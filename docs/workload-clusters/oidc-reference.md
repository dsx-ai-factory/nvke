# Workload cluster OIDC reference

This page lists the OpenID Connect (OIDC) identity providers (IdPs) that the Kubernetes API servers of NVIDIA Kubernetes Engine (NVKE) workload clusters can trust, the settings each one takes, when a setting reaches a cluster, and what NVKE refuses. To set them up, see [Configure OIDC for workload clusters](oidc.md).

## Provider kinds

A workload cluster's API server trusts up to two kinds of provider. Both are set in the values of the `nvke-controller` Helm chart, so you configure them for the whole management plane, not for one cluster.

| | Shared provider | Fleet-wide providers |
|---|---|---|
| Chart values | `nvkeOIDCAuth` | `oidc.providers` |
| Purpose | Lets the NVKE management plane and the Cluster API controllers reach the cluster with SPIFFE JSON Web Tokens (JWTs) | Lets people and automation sign in with tokens from IdPs you run |
| Number | One | Up to five |
| Audience | The cluster name | The `audiences` you list |
| Username | The `sub` claim, with no prefix | The claim and prefix you choose |
| Groups | None from the token | The claim and prefix you choose |
| Reserved identities refused | No | Yes, see [Reserved identities](#reserved-identities) |
| Kubernetes version | See [Supported platforms and versions](../overview/supported-platforms.md) | 1.34 or later |
| Which clusters have it | Clusters created while `nvkeOIDCAuth.enabled` is `true`, and clusters you turn it on for with `enableOidc` | Clusters created while the provider is listed |

A provider authenticates users and grants them nothing. NVKE binds Kubernetes roles only to the management plane's own identities; bind roles to a fleet-wide provider's usernames and groups in each cluster with the admin kubeconfig, as described in [Access a workload cluster](access.md#what-the-customer-manages).

## Fleet-wide provider fields

Each entry in `oidc.providers` takes these fields.

| Field | Required | Value |
|---|---|---|
| `name` | Yes | A label, unique among the providers. Error messages name the provider by it. |
| `issuerURL` | Yes | The issuer, compared with each token's `iss` claim. It must use `https`. Unique among the providers, and different from `nvkeOIDCAuth.issuerURL` while the shared provider is on. |
| `audiences` | Yes | The `aud` values the API server accepts. A token is accepted if it names any of them. |
| `usernameClaim` | Yes | The claim that holds the username, such as `email` or `sub`. |
| `usernamePrefix` | No | Text put in front of every username. Empty adds nothing. |
| `groupsClaim` | No | The claim that holds the user's groups. Without it, the provider's users get no groups from the token. |
| `groupsPrefix` | No | Text put in front of every group. It applies only with `groupsClaim`. |
| `requiredClaims` | No | A map of claim names to the value each must hold. A token without one of the values is rejected. |
| `caBundle` | Yes | The PEM certificate authority (CA) certificates that the API server trusts when it fetches the provider's discovery document and signing keys. It trusts no other CA for the provider, so include the root CA even when a public CA signs the provider's certificate. |
| `discoveryURL` | No | Where the API server fetches the discovery document when it cannot reach it under `issuerURL`. Tokens still carry `issuerURL` as their `iss` claim. |

`usernamePrefix` and `groupsPrefix` must not start with `system:`, `kubeadm:`, `nke:`, `nvke:` or `nvidia:`. Give each provider a different prefix, so that its users and groups cannot collide with another provider's.

## Shared provider values

| Value | Default | Meaning |
|---|---|---|
| `nvkeOIDCAuth.enabled` | `false` | Give clusters created from now on the shared provider. |
| `nvkeOIDCAuth.issuerURL` | `""` | The issuer of the management plane's SPIFFE JWTs. |
| `nvkeOIDCAuth.discoveryURL` | `""` | Where the API server fetches the issuer's discovery document when it cannot reach `issuerURL`. |
| `nvkeOIDCAuth.caBundleSecret` | Empty | `namespace`, `name` and `key` of the Secret that holds the CA the API server trusts for the issuer. |
| `nvkeOIDCAuth.tenantRbacName` | `nvke:cwe` | Name of the role and binding NVKE applies in each cluster for the management plane's identity. |

[Install the management plane](../operate/install-management-plane.md) fills in `issuerURL`, `discoveryURL` and `caBundleSecret` for the management cluster's SPIRE server, and leaves `enabled` `false`.

## When a setting reaches a cluster

The chart renders both kinds of provider into the controller's settings file, the `nvke-controller-config` ConfigMap in the `nvke-controller` namespace (`nke-controller-config` on an install that pins the old name, with `controllerConfig.name`). `nvkeOIDCAuth.enabled`, `issuerURL`, `discoveryURL` and `caBundleSecret` become the file's `oidc.managementOIDCAuth` key, with `caBundleSecret` renamed `caBundleSecretRef`, and `oidc.providers` keeps its name. `nvkeOIDCAuth.tenantRbacName` goes instead into the RBAC manifest that NVKE applies in each cluster, the `nvke-rbac` ConfigMap in the `nvke-system` namespace by default. The controller reads the file only when it starts, and the chart restarts the controller's pods whenever the file it renders changes. A cluster created before the new pods are running gets the old settings.

| Setting | When it reaches a cluster |
|---|---|
| `oidc.providers` | Copied into the cluster's record when the cluster is created. Every control-plane node of that cluster, including ones that join or are replaced later, gets that copy. A later change to `oidc.providers` reaches only clusters created afterward. |
| Whether a cluster has the shared provider | Fixed when the cluster is created, or turned on later with `enableOidc: true`, which cannot be undone. |
| `nvkeOIDCAuth.issuerURL`, `discoveryURL` and `caBundleSecret` | Read from the controller's current configuration each time a control-plane node joins a cluster that has the shared provider. A change reaches new and replaced control-plane nodes, not existing ones. |

> **Warning:** Do not change `nvkeOIDCAuth.issuerURL`, `discoveryURL` or `caBundleSecret` while workload clusters with the shared provider exist. Control-plane nodes that join afterward trust a different issuer or CA than the cluster's existing ones, so the management plane's tokens are accepted by some of the cluster's API servers and rejected by others.

On each control-plane node, NVKE writes the cluster's providers to `/etc/kubernetes/oidc/auth-config.yaml` and passes that file to the API server with `--authentication-config`.

## Limits

- At most five fleet-wide providers. The chart refuses to render more, and the controller refuses to start with more.
- Fleet-wide providers apply to every cluster created while they are listed. You cannot give one cluster a provider that others do not get, or exclude a cluster from the list.
- You cannot add, change or remove a fleet-wide provider on a cluster that already exists.
- A cluster created on Kubernetes earlier than 1.34 gets no fleet-wide providers, and upgrading it later does not add them. The controller logs `Creating cluster without the fleet-wide OIDC providers` when it creates such a cluster.
- NVKE does not check that control-plane nodes reach a provider's discovery document and signing keys.

## Reserved identities

For each fleet-wide provider, NVKE adds Common Expression Language (CEL) validation rules to the API server's configuration. The API server evaluates them after it maps the token's claims, and rejects a token whose username or any of whose groups:

- starts with `system:`, `kubeadm:`, `nke:`, `nvke:` or `nvidia:`;
- starts with `spiffe://<TRUST_DOMAIN>/`, where `<TRUST_DOMAIN>` is the management plane's SPIFFE trust domain;
- equals a user that NVKE's own role bindings name, such as the management plane's SPIFFE ID.

A fleet-wide provider therefore cannot sign in a user as a Kubernetes or kubeadm identity, such as a member of the `kubeadm:cluster-admins` group, or as the management plane, whatever its tokens claim. The API server logs `username uses a reserved prefix` or `groups use a reserved prefix` when it rejects one. The shared provider has no such rules, because it is how the management plane authenticates.

## Configuration NVKE refuses

The chart refuses to render, or the controller refuses to start with an error that begins `Error loading configuration: invalid controller config`, when:

- `oidc.providers` has more than five entries;
- a provider lacks `name`, `issuerURL`, `audiences`, `usernameClaim` or `caBundle`, or an entry of `audiences` is empty;
- two providers share a `name`, an `issuerURL` or a `discoveryURL`, or a provider shares an `issuerURL` or `discoveryURL` with the shared provider while it is on;
- `usernamePrefix` or `groupsPrefix` starts with a reserved prefix;
- `discoveryURL` is not an absolute `https` URL, has a username, password, query or fragment, or equals `issuerURL`;
- `nvkeOIDCAuth.enabled` is `true` without `nvkeOIDCAuth.issuerURL`, `spiffe.trustDomain` or `tenantAccess.enabled`;
- `spiffe.enabled` is `true` and `oidc.providers` is not empty, without `spiffe.trustDomain`;
- the chart's `env` sets one of the `NKE_OIDC_AUTH_*` environment variables, which `oidc.managementOIDCAuth` replaced.

## Related pages

- [Configure OIDC for workload clusters](oidc.md)
- [Access a workload cluster](access.md)
- [Supported platforms and versions](../overview/supported-platforms.md)
