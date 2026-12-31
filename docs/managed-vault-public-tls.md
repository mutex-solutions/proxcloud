# Managed Vault: public TLS and sign-in

This page belongs to the [Managed Vault operator guide](managed-vault.md). It prepares the public certificate source and the sign-in client. Neither publishes a Vault, enables a listener or grants project access. In this build the public edge accepts only the [listed requests](api.md#managed-vault-workload-endpoint): the sign-in of the `bao` command line is one of them. The [browser console of OpenBao](#the-browser-console) is off until you turn it on.

## Public certificate

Use the same `spec.vault.host` for the browser, CLI and certificate. The private API and peer certificates are separate. For a managed public certificate, include one of these `tls` blocks in the [Vault preparation request](managed-vault.md#2-prepare-the-namespace-and-claim). Either one supplies the source Secret `bao-<installation-id>-public-tls` in namespace `vault`.

**Name that Secret for the edge.** In the same request, set `vault.native.publicCertificateSecret` to `bao-<installation-id>-public-tls`. The `tls` block and this name are fixed once the namespace is prepared. The public edge does not mount the source: [edge enrollment](api.md#managed-vault-edge-enrollment) copies it into a new immutable Secret, the bundle named in `tlsSecret`. Use another name for the bundle, and do not build it by hand.

| Source | `tls` | After namespace preparation and before preparing the Raft claim |
| --- | --- | --- |
| Public CA upload | `{"mode":"upload"}` | `PUT …/certificates/vault` with the server certificate followed by its intermediates and the matching private key. |
| Let's Encrypt DNS-01 | `{"mode":"acme-dns-cloudflare","acmeEmail":"ops@example.org"}` | `PUT …/store-acme-token` with `use: vault`, `provider: cloudflare` and a dedicated API token with DNS edit permission on the host's zone. |

These are [operator API](api.md) calls under `/api/v1/admin/platform/installations/{id}`. Send credentials over TLS, never as command arguments. A PUT while the host is still a draft stores the input only: repeat it after the namespace is prepared. The portal reserves an empty Secret, checks the namespace again and writes only to that Secret’s UID and revision. If a credential PUT is interrupted after the write, you can repeat the PUT with a new credential. Do not edit, copy or relabel the Secret. Claim preparation checks the source without changing it and refuses a missing, replaced or modified source.

For DNS-01, the token PUT also installs a Kubernetes `ValidatingAdmissionPolicy` and binding for this installation’s certificate resources. Keep both in place while Argo or cert-manager can reconcile them. Claim preparation verifies enforcement and refuses an existing issuer, certificate, account key or serving Secret. The chart requests the certificate only after bootstrap; the source is complete when `Certificate/bao-<installation-id>-public` is Ready. Enroll the edge only then. The DNS token never goes into chart values. No Vault TLS block means no managed public certificate.

**Check** shows `vault-tls` and warns at 30 days to expiry. Without a recorded edge enrollment it checks the upload or cert-manager status. With one it checks the certificate the edge actually serves.

### Serve and renew it

1. Prepare the claim and [start the voter](managed-vault-raft-claim.md#start-the-voter) until its phase is `running`. The source must be complete.
2. Follow [Enroll or renew the native edge](../deploy/charts/proxcloud-vault/README.md#enroll-or-renew-the-native-edge) and call `POST …/vault/enroll-native` until it answers `204`. The edge now serves the certificate.
3. To renew, first renew the source: repeat the upload PUT with a new certificate, or check that DNS-01 has renewed it. This alone does **not** change what the edge serves. Then call `enroll-native` again with a **new** `tlsSecret` name and run Check. Native requests pause until the new bundle is confirmed.

## Customer realm client

Use a separate Keycloak customer realm with [organization SSO](auth.md). Do not use `master` or an operator realm. Use a dedicated client secret, shared only with the Vault OIDC configuration. Do not grant the portal `manage-clients`. Supply the **complete** list of public DNS names whenever adding or retiring a location.

### Helm

Create a Secret named `vault-oidc` in the portal namespace with the `client-secret` key. With the customer issuer, console URLs, realm job and SSO already configured, add the following values and rerun the realm job on upgrade:

```yaml
keycloakConfigCli:
  enabled: true
  vault:
    existingSecret: vault-oidc
    hosts: [vault.east.example.org, vault.west.example.org]
```

An empty list leaves the client out. The realm job keeps unmanaged clients, so to retire the **last** host also disable the client in Keycloak.

### Production Compose

From `deploy/compose` after the normal installation, use a protected file outside the install directory, readable only by the operator, containing one assignment to `PROXCLOUD_VAULT_OIDC_CLIENT_SECRET`. With Docker Compose supporting `run --env-from-file`, run:

```sh
python3 vault-oidc.py vault.east.example.org vault.west.example.org > clients-vault.json &&
docker compose run --rm --env-from-file /run/secrets/vault-oidc.env \
  -v "$PWD/clients-vault.json:/config/clients.json:ro" keycloak-config
```

The output contains substitution references, not credentials. Do not place it or the secret file under `keycloak-config`. The default import there stays unchanged. Repeat the command for host changes; disabling the last host requires disabling the client in Keycloak.

### Connect the portal

The portal configures `auth/oidc` in the namespace of a project when a person starts a sign-in there. Give it the same client secret. It needs the enabled [private listener](../deploy/charts/proxcloud/README.md#optional-private-listener-for-enrolled-vault-edges), organization SSO, and a customer issuer at `https://` with a lower-case DNS name or an IPv4 address. All endpoints in the issuer's discovery document must be on that host.

| Install | Client secret | CA of an issuer that no public CA signed |
| --- | --- | --- |
| Helm | `api.vaultNative.oidcSecret`: a Secret with the key `client-secret`, for example `vault-oidc` | `api.vaultNative.oidcCASecret`: a Secret with the key `ca.crt` |
| Compose with `compose.vault-native.yaml` | `VAULT_OIDC_CLIENT_SECRET` in `.env` | `VAULT_OIDC_CA_FILE=/etc/proxcloud/vault-native/issuer-ca.crt`, with that file in `VAULT_NATIVE_TLS_DIR` |

On a site that the installer made, the same values go under [`proxcloud.portal_values`](install.md#more-portal-settings).

After you turn this on or change the issuer, **Apply** each platform with Vault. The Apply lets its voters reach the host and port of the issuer, and nothing else outside the cluster. Then the portal restarts with the new secret, and the next sign-in in each namespace uses it.

- **Roles:** `reader` (the default) and `writer` hold exactly the people who may have a CLI token with these rights at that moment. The portal computes them for every sign-in, so there is no membership to synchronize. If nobody has the right, the role is removed. If membership cannot be read, there is no sign-in.
- **At the end of a sign-in** the portal reads the rights again and applies the sign-in rules of organization SSO, also to local accounts. It saves the session and its audit record before it gives out the token, and revokes the token if either fails. Every later request checks the person again. Administrators see and revoke these sessions under **Native sessions**.
- **Use:** `bao login -method=oidc` with `BAO_ADDR` and `BAO_NAMESPACE` set, and `role=writer` for a token that can also write. The callback modes `direct` and `device` and another port are refused. After an update from a build without sign-in, [renew the native edge](../deploy/charts/proxcloud-vault/README.md#enroll-or-renew-the-native-edge).
- **Switching off:** Remove the client secret. New sign-ins answer `404`, and open sessions from a sign-in stop at once.
- **Limits:** A token lives at most one hour, has no default policy and no administrator rights. A namespace with more than about 950 readers cannot use sign-in; [short CLI tokens](managed-vault.md#5-customer-enable-and-clients) still work there.
- **A Vault that was started with an earlier build** has no right to `auth/oidc` in its provisioner policy, and no login of the installation can change that policy. Sign-in needs a Vault that this build started.

### The browser console

Customers can use the browser console of OpenBao at `https://<vault.host>/ui/`. It is off by default, for each platform. Turn it on in this order:

1. Connect the client and the portal as above, and Apply. Check that `bao login -method=oidc` works for one project.
2. Call [`enroll-native`](api.md#managed-vault-edge-enrollment) with `"ui": true` and a **new** `tlsSecret` name until it answers `204`. In the console, tick **Serve the browser console of OpenBao** under **Workload edge**. Requests of applications pause until the edge is confirmed.
3. [Restart the voters](managed-vault.md#three-voters): OpenBao reads this setting only at its start. With one voter, delete its pod in a maintenance window; Vault does not answer until it is back.

Then **Connect** in the customer console shows **Open in OpenBao**. The portal shows it only when it can load the page from the Vault, so a missing link after step 2 means that the active voter still waits for its restart. The link names the namespace and has no token: the person signs in there, with the rights of the role `reader`, or `writer` if they enter it.

The console shows and changes the secrets under `secret/` within the limits of the [listed requests](api.md#managed-vault-workload-endpoint). It has menus for more than that, such as access and policies; those requests are refused. Transit keys are not listed there.

To turn it off, repeat steps 2 and 3 with `"ui": false`. The page and the link are gone as soon as step 2 is confirmed. A renewal of the edge without `ui` keeps the setting.

### External realm template and Check

For a separately managed customer realm, run `python3 vault-oidc.py --client vault.east.example.org vault.west.example.org` in `deploy/compose` for the [client template](../deploy/compose/keycloak-config/vault-client.json.tmpl) with your hosts and **without** the import placeholder. Import that output as a client and generate a confidential secret in Keycloak. Do not import the `.tmpl` file directly.

- `proxcloud-vault` uses OpenID Connect authorization code flow only, with client authentication on. No implicit flow, password grant or service account. The audience mapper names `proxcloud-vault` in both ID and access tokens.
- Set default scopes `basic` and `email` for `sub`, `email` and `email_verified`, plus [the `proxcloud-sso` scope](../deploy/charts/proxcloud/files/keycloak-sso.json). Its `idp` mapper reads the `identity_provider` session note into the ID and access tokens, not UserInfo. Its `proxcloud_sso` mapper puts the text `true` into the ID token: OpenBao refuses a sign-in without it, because a missing `idp` then says nothing. Keep the scope in the token scope list. In a realm that already has the scope, add the `proxcloud_sso` mapper by hand.
- In Keycloak and the OpenBao role allow only `https://<host>/ui/vault/auth/oidc/oidc/callback` per host and `http://localhost:8250/oidc/callback`. No wildcard, namespace query or extra port. Use `namespace_in_state=true`.

**Check (`vault-oidc`, offline):** compare the expected customer issuer and broker alias with the actual client settings and fields from a verified brokered ID token. Pass JSON on stdin with `client` (the non-secret fields shown by `--client`, including the audience mapper) and `claims` (`iss`, `azp`, `aud`, `sub`, `email`, `email_verified`, `idp` and `proxcloud_sso`), all from the ID token. After confirming the account, you can redact nonempty subject and email values to `user-1` and `user@example.org`. Leave missing fields absent. Never supply raw tokens, a client secret or a full realm export.

```sh
python3 vault-oidc.py --check https://id.example.org/realms/customers work \
  vault.east.example.org vault.west.example.org < check-input.json
```

This checks configuration and claim values, not signatures or authorization. Test a local sign-in separately. A missing broker claim alone does not prove a local login. A host not on the list must be refused.
