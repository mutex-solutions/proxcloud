# Managed Vault and External Secrets Operator: offline reference

**22.08 is on hold. Do not deploy this reference to a managed Vault installation.** The [example](examples/vault-kubernetes-eso.yaml) is rendered from synthetic data and uses `vault.example.invalid`. It installs neither ESO nor a Vault authentication mount, and it contains no value or credential. The current Managed Vault edge accepts AppRole login and exact KV reads; it does not accept Kubernetes login. Do not point ESO at Bao's private listener, proxy generic Vault paths, or use a static token or a SecretID to fill the gap.

## What the contract checks

`internal/cloud/vaulteso` checks read-only observations before rendering a namespaced `SecretStore` and a single `ExternalSecret`. It has only a fixture observer. No API route or client invokes it. A future observer would need authenticated, independently read evidence for all of the following, with no selection by default:

| Boundary | Required evidence |
|---|---|
| Project and provider | An enabled project under the same organization, an active Vault service attachment, and an explicitly linked, managed Kamaji provider and cluster in the same project and location. Select with both cluster cloud-resource ID and Kubernetes service ID. Also match the provider-local external ID and immutable cluster incarnation, not a display name or the issuer shared by Kamaji clusters. |
| Vault generation and item | Match the current installation, Vault cluster, seal, namespace path **and** namespace ID. KV v2 mount `secret`; one exact active item, the recorded inventory ID for that path. Refuse a pending item or a new item using the old path. |
| Tenant namespace and account | The named Kubernetes namespace and dedicated ServiceAccount must exist in that exact cluster and match the recorded UIDs. Refuse deleted, terminating or recreated objects. The store and sync object are both namespaced; the store's ServiceAccount reference is intentionally in the same namespace. |
| ESO | An operator-installed, reviewed ESO controller and served `external-secrets.io/v1` CRDs. Confirm that exact controller may call `serviceaccounts/token` for the named account and can reach the reviewed HTTPS endpoint under ordinary TLS verification. Limit who can create or change ESO objects, request its account tokens, read its target Secrets, or create workloads in the namespace. Do not share a privileged ESO controller or account across tenants. |
| Kubernetes authentication | Use the established Kubernetes auth method with a dedicated account, exact audience, exact namespace/name, and `serviceaccount_uid` alias. The reviewer and pinned API identity must belong to that cluster; no shared issuer as trust. Require a short explicit maximum token lifetime (the fixture uses five minutes), omit default policy and namespace selectors, and check the resulting effective policy including identity-derived policy. |

The example reads the `value` property at `checkout/demo`. The corresponding **only data ACL** in that generation is:

```hcl
path "secret/data/checkout/demo" {
  capabilities = ["read"]
}
```

`property` chooses what ESO copies; it is not a per-field Vault capability. Anyone who can use the account's Vault role can read the full document at that path. Put unrelated fields in distinct paths. No parent list, metadata, wildcard read, write, or Transit authority belongs to this role. Nothing here issues credentials, calls `TokenReview`, or decides which production component may hold the reviewer role.

## Before offering Kubernetes login

1. Decide and implement the native authority flow. The current design leaves the verifier choice open, requires the exact cluster and audience, and does not allow Bao to reach tenant APIs. In particular, the reference's standard Kubernetes auth shape is **not** permission to give Bao tenant API egress or to forward review traffic through an unapproved intermediary. Do not change the existing AppRole edge as a shortcut.
2. Specify who enrolls the cluster and creates/revokes the binding, how the review authority is separated and rotated, and how the portal will recheck the project attachment, organization, cluster and namespace/account UIDs, item and recovery generation at login and read time. A normal Kubernetes role binds account and namespace **names**; `serviceaccount_uid` chooses the identity alias, not an allowlist of UIDs. The offline matcher does not make ESO or the auth mount enforce the recorded UIDs.
3. Verify the pinned ESO client against the exact edge route set and minimum policy. In addition to login and KV reads, versions may call mount discovery, health, token lookup or renewal during validation and refresh. Review each needed operation explicitly; if the strict contract is unsupported, keep 22.08 off rather than enabling generic pass-through or weakening the role.
4. After the RC gate, prove a workload gets a fake value on a real managed cluster and repeats after an upgrade. Exercise wrong cluster, namespace, account, audience, path, role and generation; recreated objects, transfer, suspension, revocation and backend outage; and ESO refresh and expiry. An old Kubernetes Secret can remain after Vault access fails or is revoked (`Retain` in the example). Document and test cleanup and value rotation separately; revoking a read cannot recall a copied value.

The fixture proves only binding comparison and manifest shape. It is not evidence of a working auth path, deployable ESO integration, or release readiness.
