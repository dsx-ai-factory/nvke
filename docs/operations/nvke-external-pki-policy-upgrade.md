# Upgrade external PKI signing policies

Scope: restrict each cluster's Vault signing policy to its three CA names and pinned parameters after #2846.

The NVKE controller writes the hardened policy when `EnsureClusterVaultAccess`
runs. A controller upgrade alone does not rewrite the policies of clusters that
already finished provisioning. The policy name and login role stay unchanged.

1. Pause external-PKI cluster creation during the upgrade.
2. Update the node-agent artifacts used for new control-plane hosts before deploying the hardened controller. The new agent sends `max_path_length` as the string `"0"`. Vault and OpenBao accept that value, but their ACL allowlists distinguish it from a JSON number. Older agents that send numeric `0` cannot sign through the hardened policy.
3. Deploy the hardened controller.
4. Read each existing external-PKI cluster's UUID and pinned values from `clusters.external_pki`. Use the stored values, because the current deployment configuration can differ from a cluster's pinned configuration.

With the site's normal read-only database access, inventory the affected records:

```sql
SELECT id, external_pki
FROM clusters
WHERE external_pki IS NOT NULL;
```

For each record, use `pkiMount`, `rootIssuerID`, `caTTLSeconds`, `vaultNamespace`
and `vaultPolicy`. The policy name must be `nvke-cluster-<cluster UUID>`. Replace
the placeholders below with that record's values and save the policy locally:

```hcl
path "<pkiMount>/issuer/<rootIssuerID>/sign-intermediate" {
  capabilities = ["update"]
  required_parameters = ["csr", "common_name", "ttl", "format", "max_path_length", "use_csr_values"]
  allowed_parameters = {
    "csr" = []
    "common_name" = ["<cluster UUID>-kubernetes-ca", "<cluster UUID>-etcd-ca", "<cluster UUID>-front-proxy-ca"]
    "ttl" = ["<caTTLSeconds>s"]
    "format" = ["pem"]
    "max_path_length" = ["0"]
    "use_csr_values" = [false]
  }
}
```

1. Set `VAULT_ADDR` to the site's Vault endpoint.
2. Set `VAULT_NAMESPACE` to the record's `vaultNamespace`.
3. Authenticate with the site's policy-management credential.
4. Write the replacement policy with `vault policy write <vaultPolicy> <local-policy-file>`.
5. Use a disposable cluster's own-role token to make sure that its three names succeed and a peer's three names receive HTTP 403.
6. Resume external-PKI cluster creation with the updated node-agent artifacts.

Do not replace the cluster's pinned issuer, fingerprint, TTL or CA files as part
of this policy update. Existing component certificates still renew locally.
The policy update also restricts tokens already issued under the policy name,
but it does not revoke certificates that the old policy authorized.
