# Managed Vault and External Secrets Operator: offline reference

**Do not deploy the example to a managed Vault installation.** The endpoint accepts the [login of an enrolled account](#log-in-with-an-account-token), but the [example](examples/vault-kubernetes-eso.yaml) is rendered from synthetic data and uses `vault.example.invalid`. It installs neither ESO nor a Vault authentication mount, and it contains no value or credential. Do not point ESO at Bao's private listener, proxy generic Vault paths, or use a static token or a SecretID to fill the gap.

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

`property` chooses what ESO copies; it is not a per-field Vault capability. Anyone who can use the account's Vault role can read the full document at that path. Put unrelated fields in distinct paths. No parent list, metadata, wildcard read, write, or Transit authority belongs to this role. The offline contract itself issues no credentials and calls no `TokenReview`.

## Enrol an account

For this example, a Vault administrator enrols one service account with read access to one existing secret, in the console (**Application logins → New application login… → Kubernetes service account**) or with `POST /api/v1/project/{id}/vault/approles` and `kubernetes: {clusterId, namespace, serviceAccount}` ([API](api.md#managed-vault-application-logins)). This also needs the right to manage cloud resources, because the portal reads inside the cluster. It writes nothing there.

The portal goes through the same journaled steps as for an AppRole login: it creates the generated policy and a role with only that policy, and reads both back. The policy can also grant a KV prefix or a named Transit key; this example uses exact read. It issues no SecretID. The answer and the login list show the role (the login ID), the audience, which is different for every login, and the Vault namespace. None of them is a secret.

Revoking the login blocks it and its sessions first and then removes the role and the policy. A transfer or suspension of the project, a new Vault generation, and a secret deleted and created again at the same path end the login as well. Other logins are not affected.

## Log in with an account token

Clients use the workload endpoint `https://<vault.host>`, the Vault namespace of the login, the mount `kubernetes` and the role of the login. The service account token must have exactly the audience of the login. The [request](api.md#managed-vault-workload-endpoint) is the Kubernetes login of OpenBao and Vault clients; other mount names answer `404`.

1. The portal finds the login by its role and checks the project, the attachment, the Vault generation and the expiry of the login.
2. The enrolled cluster reviews the token, as described below.
3. The portal makes a SecretID for the role of this login, valid for one use and one minute, and signs in at Vault with it. The SecretID never leaves the portal, and the account token is never sent to Vault.
4. The answer is a token for at most five minutes with the one policy of the login. It cannot be renewed: when it ends, the client logs in again. It counts against the 100 native sessions of the binding until it ends or the client revokes it.

Each read checks the project, the attachment, the Vault generation, the login and the secret again. The cluster and the account are checked at login only, so an account that was deleted can read for at most five more minutes. Revoke the login to stop it at once.

## How the portal checks an account token

At enrolment the portal finds the cluster among the project's own, in the location of the Vault, and records three UIDs that it reads from the cluster: the namespace `kube-system` (the cluster itself), the workload's namespace and its ServiceAccount. The location of a cluster is the Proxmox provider recorded when it was made, not the setting of its Kubernetes provider, which may serve several. A cluster from before there was such a record counts only when the project has a single Proxmox provider that it can be on. The portal does not check the ESO installation, its CRDs or its rights: when they are wrong, ESO gets no token.

At login the portal reads the same three UIDs again, and only when none has changed does it send the token to that cluster in a `TokenReview` for the enrolled audience. It accepts the token when the cluster says that it is valid for exactly that audience and belongs to the recorded account name and UID. A cluster, namespace or account that was deleted or made again, another audience, a review that reports an error, and a cluster that does not answer within ten seconds all refuse the login. The portal reads and sends all of this only over HTTPS that it checks against the CA in the kubeconfig it holds for the cluster. The token is never stored or logged, and an error does not repeat what the cluster answered.

The issuer is no evidence, because managed clusters can share one. Enroll again after a cluster, a namespace or an account was made again.

## Before deploying the operator

1. The portal verifies the account token, by `TokenReview` at the managed cluster's own API with the kubeconfig that the portal already holds for that cluster (see below). Bao never reaches a tenant API, and no reviewer credential is handed to it.
2. Enrolment, login and revocation are in place (see above). A normal Kubernetes role binds account and namespace **names**; `serviceaccount_uid` chooses the identity alias, not an allowlist of UIDs. The portal compares the UIDs itself, and Bao has no Kubernetes auth mount.
3. Verify the pinned ESO client against the exact edge route set and minimum policy. In addition to login and KV reads, versions may call mount discovery, health, token lookup or renewal during validation and refresh. Review each needed operation explicitly; if the strict contract is unsupported, do not deploy the operator rather than enabling generic pass-through or weakening the role.
4. After the RC gate, prove a workload gets a fake value on a real managed cluster and repeats after an upgrade. Exercise wrong cluster, namespace, account, audience, path, role and generation; recreated objects, transfer, suspension, revocation and backend outage; and ESO refresh and expiry. An old Kubernetes Secret can remain after Vault access fails or is revoked (`Retain` in the example). Document and test cleanup and value rotation separately; revoking a read cannot recall a copied value.

The fixture proves only binding comparison and manifest shape. It is not evidence of a deployable ESO integration or release readiness.
