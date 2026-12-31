# Sync Managed Vault fields to a Kubernetes Secret

Enrol a service account to get a namespaced `SecretStore` and `ExternalSecret` for [External Secrets Operator (ESO)](https://external-secrets.io/). You apply the YAML to the enrolled cluster. ESO signs in with a short-lived service account token and copies selected fields of one KV v2 path into a Kubernetes Secret. The portal does not install ESO, apply objects or put credentials or values in the YAML. The [synthetic example](examples/vault-kubernetes-eso.yaml) shows the format only; its host and login are not live.

## Before enrolment

- **Platform operator:** Enable the [native workload endpoint](managed-vault.md#5-customer-enable-and-clients) for the location. The portal must reach the managed cluster API over verified HTTPS, read namespaces and service accounts and create `TokenReview` requests. Do not give Vault a reviewer token or expose its private listener.
- **Cluster operator:** Install [ESO v3.0.0](https://github.com/external-secrets/external-secrets/releases/tag/v3.0.0) with the Vault provider and `external-secrets.io/v1` CRDs. The YAML is written for this version. The ESO project [supports only its newest minor version](https://external-secrets.io/latest/introduction/stability-support/); before you move to another one, repeat the dry run below with its CRDs. Use a controller watching the workload namespace that handles stores without a controller class. It must resolve and trust the public Vault HTTPS host and reach it on port 443. Do not disable TLS verification.
- **Access:** Create a dedicated ServiceAccount in that namespace. Give the ESO controller `create` on core `serviceaccounts/token` for **only that account** (`resourceNames` in a namespaced Role), in addition to its permissions to reconcile the two objects and manage their target Secret. The enrolled account itself needs no Secret read or token review rights. Do not provision a static account token. Restrict who can edit ESO objects, request account tokens, run pods as the account or read the target Secret. Do not share a privileged controller between tenants.
- **Workload owner:** Choose a managed cluster of this project in the Vault location and an existing secret. Check that the latest live version contains the fields you need. **A login reads the whole path.** Selecting fields only controls what ESO copies. Put unrelated data at another path.

## Enrol an account

A Vault administrator enrols one service account. This also needs the right to manage cloud resources, because the portal reads inside the cluster. It writes nothing there. The YAML is returned only for a grant that reads one exact KV path: exact read, as in this example, with or without update. A KV prefix or Transit grant, or update without read, gets no YAML and refuses `fields`.

The portal goes through the same journaled steps as for an AppRole login: it creates the generated policy and a role with only that policy, and reads both back. The policy can also grant a KV prefix or a named Transit key; this example uses exact read. It issues no SecretID. The answer and the login list show the role (the login ID), the audience, which is different for every login, and the Vault namespace. None of them is a secret.

In **Managed Vault → Application logins → New application login…**, choose **Kubernetes service account**, select the cluster, the **Exact KV path** target with **read** and the path, and enter the namespace and account. In **External Secrets Operator fields**, enter field names separated by commas, not values. Leave it empty for `value`. Choose **Review grant → Confirm access → Download ESO YAML** before refreshing the list.

Alternatively, send this body with the signed-in customer's [application login request](api.md#managed-vault-application-logins), `POST /api/v1/project/{id}/vault/approles?serviceId={vaultServiceId}&location={location}`:

```json
{
  "name": "checkout-sync",
  "path": "checkout/demo",
  "days": 90,
  "kubernetes": {
    "clusterId": "cluster-resource-id",
    "namespace": "checkout",
    "serviceAccount": "checkout-eso",
    "fields": ["username", "password"]
  }
}
```

Use the cluster's cloud resource ID. Enrolment needs Vault administration, Vault read, cloud API access and cloud resource management. The portal checks the account and creates and verifies the exact-path policy and role. It does not read the secret or check the ESO installation. No SecretID is issued to the customer.

Save the returned YAML string, for example `jq -er '.data.kubernetes.esoYaml' response.json > vault-eso.yaml`. The list retains the role (login ID), audience and Vault namespace, not the YAML or field selection. If you lose the response, check the list and revoke the unused grant before issuing another.

## Apply and check the sync

Inspect `vault-eso.yaml`. Check the public server against the operator's confirmed endpoint, the Kubernetes namespace and account, the Vault namespace and the `kubernetes` mount. The role and audience must match the login list. Both objects and the target Secret use the audience as their name: `proxcloud-vault-<login ID>`. Each `secretKey` matches one `remoteRef.property`. For a path starting with `secret/`, the key includes the full `secret/data/` prefix so ESO does not strip part of the path.

Set `CTX` to the enrolled cluster's context, `NS` to the enrolled namespace and `NAME` to the audience. Check that the three names are unused. Stop on a collision or an error; do not take over an existing object.

```sh
kubectl --context "$CTX" -n "$NS" get "secretstore/$NAME" "externalsecret/$NAME" "secret/$NAME" --ignore-not-found -o name
kubectl --context "$CTX" -n "$NS" apply --dry-run=server -f vault-eso.yaml
```

If the first command returned no names and the dry run succeeded, apply and check readiness without printing the Secret:

```sh
kubectl --context "$CTX" -n "$NS" apply -f vault-eso.yaml
kubectl --context "$CTX" -n "$NS" wait --for=condition=Ready --timeout=2m "secretstore/$NAME" "externalsecret/$NAME"
kubectl --context "$CTX" -n "$NS" get "secret/$NAME" -o custom-columns=NAME:.metadata.name,VERSION:.metadata.resourceVersion
```

Mount the Secret read-only in the workload. If the store is not ready, check controller scope, token request permissions, TLS trust and the login's expiry. If only the sync fails, check the path and field names against the latest live version. Do not substitute a static Vault token.

## Refresh, reissue and remove

- **Refresh:** Save a new version with the selected fields. ESO asks for the latest version every minute. Check the `ExternalSecret`'s `status.refreshTime` and `Ready` condition and, for changed values, a new target `resourceVersion`. Allow for volume propagation. Reload clients that cache data; restart pods using environment variables or `subPath` mounts.
- **Reissue:** Before expiry or after recreating the cluster, namespace or account, enrol again under a new login name. Apply the new file, verify readiness and switch the workload to the new Secret. The role, audience and target name change. A Kubernetes login has no SecretID to replace.
- **Remove:** Revoke the old login to stop its sessions. `deletionPolicy: Retain` means that loss of Vault access or deletion of the source does **not** erase copied data. Verify the old context, namespace and names, and record the target's UID and owner before removing the old `ExternalSecret` and `SecretStore` with `kubectl --context "$CTX" -n "$NS" delete -f vault-eso.yaml` using the **old** file. `creationPolicy: Owner` normally lets Kubernetes garbage-collect the target. Check `kubectl --context "$CTX" -n "$NS" get "secret/$NAME" --ignore-not-found -o name`. If a copy remains, verify its UID and that it belonged to the removed `ExternalSecret` before explicitly deleting that Secret. Never delete a replacement by name. Rotate the source value if a previous recipient must lose access.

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
