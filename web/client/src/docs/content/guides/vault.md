# Managed Vault

Open **Platform → Managed Vault** in a signed-in customer session and choose a location. If no Vault is attached, the menu entry is hidden. An attachment is not proof that the service can accept data: the page waits for the project API to confirm readiness and access in that exact location. It does not try another location if the check fails.

## Enable Vault for a project

Opening the page or choosing **Check status** does not create anything. **Enable for project…** appears only when the project API confirms that namespace setup can start or safely continue here and your interactive session holds both `vault:admin` and `project:cloud_resource:manage`. A disabled Vault without this confirmation has no enable button.

Review the project, location and Vault service IDs, then choose **Confirm enable**. The console checks eligibility again before it sends one setup request. Secret and key controls stay closed until the API confirms the namespace is ready. If setup is not confirmed, select **Check Vault status** for the same location; do not assume failure or submit another request blindly. If the status is **Pending** and **Resume setup…** is offered, review the same location and choose **Confirm resume**. That continues the saved setup rather than starting a second namespace. Closing the page cannot undo a request the server has already accepted.

### What the page shows

Before and after you enable Vault, the page shows for the chosen location:

- the price of a secret path and a Transit key, or that no price applies
- the limits, and when your usage was last measured. **Late** means that a measurement was missed
- the time of the last backup, and a warning if the next one is late
- a warning if the location runs on one server. Vault is then unavailable while that server is down, and a lost disk goes back to the last backup
- for Vault administrators, when the next application login expires

People with Vault read and project cloud API access also see the address, the namespace and the mounts under **Connect**. If that button is missing although you have both rights, the endpoint for workloads is not ready in this location.

**Who can read your data:** everyone with Vault read in this project, and every workload you give a login. Vault encrypts what it stores, but requests pass through this platform in plain text, and the people who run the platform must be trusted: they could obtain the data. Encrypt a value yourself before you save it if they must not read it.

## Save and recover a secret

1. Under **Secrets**, enter a new path such as `shop/db`. Use labels, not confidential information, for paths, field names and key names.
2. Enter a JSON object whose values are strings, then choose **Create secret**. For example, `{"user":"demo"}` is a valid field map. Creating a path never overwrites an existing one.
3. Choose **List paths**, select a path, then select a version. These lists contain metadata only. **Reveal** requests the selected version's fields; leave them hidden unless you need them.
4. To update the path, supply the complete replacement field map. If someone else changed the current version, the write is refused. Check status, reload that path, review its history and decide whether to write again. If the console says that the Vault takes no new data at the moment, nothing was saved and what you typed stays in the form: reads go on, and your platform operator can see the reason.
5. **Restore as a new version** copies a live older version forward. **Soft delete** hides the selected version; **Undo soft delete** makes it readable again. Neither action destroys all history or erases backups.

## Destroy a version or forget a path

In **Versioned secrets**, load the secret history. A Vault admin with an interactive session can:

- **Destroy version**: type the exact path, a space, and the version number. The selected version cannot be revealed, undeleted, or restored from the live vault. Other versions remain and the path still uses a paid slot.
- **Forget path**: type the exact path. This deletes all versions, ends app access for that item, and releases one paid slot after Vault confirms the path is absent. Older snapshots may still contain the secret.

After an unconfirmed change, refresh status and history. Do not reconfirm a replacement with the same path as though it were the old item.

## After your operator restores a location

A restore puts the whole location back to an earlier backup. All application logins and sessions end: create new logins and give them to your applications. If your project had no changes after the backup, it is ready again at once. Otherwise the page says that Managed Vault is closed after a restore. Your data is kept, but nothing can read or write it until a Vault administrator of the project has reviewed it:

1. Open **Vault** in the project. The page lists the secrets and keys that are lost, that are back at another version, or that are in the backup but not recorded in your project. It never shows a value.
2. Check the people with access. The restore can have brought back somebody whose access you had removed. Remove them first, then choose **Check status**.
3. Type the project name and choose **Open Vault**. If something changed in the meantime, nothing is opened: choose **Check status** and look again.
4. Write the lost secrets again and make new application logins.

Unknown secrets and keys stay in quarantine. You may have deleted them after the backup. They are listed when you load the secrets or keys, count toward your limit and are not charged, but nobody can read or use them. An administrator can choose **Release…** to take one into the project again. If the page says that the backup does not have a complete Vault for your project, remove the Vault and enable a new one.

A version that you deleted or destroyed after the backup can be back, and so can an earlier minimum version of a key. Check both and repeat what you need.

## Use a Transit key

An administrator can create a named, non-exportable key. The name starts and ends with a letter, a digit or `_`. Choose an existing key to encrypt or decrypt. For encryption, supply the bytes as standard padded base64; for decryption, supply the Vault ciphertext. Base64 is not encryption: handle the encoded plaintext like the original value. Store the ciphertext in your application. Rotation advances the key version but does not rewrite data already encrypted. A key can be rotated once an hour.

Before retiring a version, decrypt any ciphertext you still need and re-encrypt it with the latest version. Check that your application can read the replacement. Under **Transit keys**, choose **List keys** and select the key. Vault administrators can then:

- **Change minimum version…** after rotating. Raising the minimum blocks decryption of older ciphertext. Lowering it restores access to those versions. This setting does not erase any versions.
- **Delete key…** to remove every version. Check the name and type it exactly to confirm. **All ciphertext for this key becomes unreadable.** Creating another key with the same name cannot recover it. Deletion does not erase existing backups.

If the version changed or the request was interrupted, check status and reload the list before acting again. A key awaiting verification can be missing from the list but still count toward your limit. The slot is released only after Vault confirms the key is gone.

Revealed values and Transit results hide after 30 seconds. Closing the Vault or hiding the browser tab clears pending drafts and results. An accepted write may still complete after you leave; inspect the history before repeating it.

## Review Vault activity

**Organization → Audit log** and its export show recorded Vault activity for your organization, including console actions and sign-ins, reads, writes, and refusals at the native address. This includes earlier events. You need `organization:audit`, which organization owners, admins, and custom roles with that permission hold. The personal **Security log** does not show these events.

An `INTENT` event records an attempt before the operation runs; it does not report success or failure. Vault audit events can identify the user or application login and the affected item by ID, but do not contain secret paths, values, or tokens. Operators with audit access can view the events in the operator audit log. Operator and system events do not appear in the organization log.

## Use the OpenBao command line

Open **Connect** in the location. It shows the address and the namespace of this project. Choose **Get a CLI token** and have the terminal ready: the token is shown once, for 30 seconds. It reads every secret of this project and location, and it can write only if you ask for that and have the right. It never administers Vault. It ends after one hour or with your sign-in, whichever is first: at most five minutes unless your operator allows longer sign-ins. You can have five open tokens at a time.

```sh
export BAO_ADDR=https://vault.example.net
export BAO_NAMESPACE=p-0123456789abcdef01234567-0123456789abcdef01234567
export BAO_TOKEN_PATH="$XDG_RUNTIME_DIR/bao-token"   # in memory, for your account only
bao login > /dev/null                                # paste the token at the prompt
bao kv list -mount=secret shop
bao kv get -mount=secret -field=user shop/db
bao token revoke -self && rm -f "$BAO_TOKEN_PATH"    # when you are done
```

`BAO_TOKEN_PATH` is a file name, not the token. The command line writes that file so that only you can read it, and on a Linux desktop or server with systemd it never reaches a disk. Without this line the token goes to `~/.vault-token`. Never pass a token as an argument or in `BAO_TOKEN`: other programs and the shell history can see it.

`bao kv metadata get`, `bao token lookup` and `bao token capabilities` work too.

A token that was issued for writing can also change secrets and encrypt:

```sh
bao kv put -mount=secret -cas=0 shop/api user=demo      # 0 creates the secret
bao kv put -mount=secret -cas=1 shop/api user=other     # else the current version
bao kv delete -mount=secret -versions=2 shop/api
bao kv undelete -mount=secret -versions=2 shop/api
bao write transit/encrypt/orders plaintext="$(printf demo | base64)"
bao write transit/decrypt/orders ciphertext=vault:v1:…  # needs no write token
```

Every write needs `-cas`, and every value is text. Take real values from a file with `user=@file`, so that they stay out of the shell history. The command fails if somebody else changed the secret since that version, or if your project has no place for another secret. To change one field, use `bao kv patch -method=rw`. Name one version for each deletion. A Transit key must exist: create, rotate and delete keys, and destroy versions permanently, in the console.

The token appears under **Native sessions**, where a Vault administrator can revoke it. A script can ask for one with `POST /api/v1/project/{id}/vault/token` and your console session, see the API documentation.

### Use the browser console of OpenBao

If **Connect** shows **Open in OpenBao**, your operator serves that console in this location. The link opens it in a new tab with your namespace filled in. Choose **Sign in with OIDC Provider** and use your own account: allow the pop-up window. Leave the role empty to read, or enter `writer` to change secrets too, if you have that right. The link itself holds no token.

You can browse, read, create, change and delete secrets under `secret/`. Other menus of that console, such as access and policies, answer with an error. Transit keys, permanent deletion and application logins stay in this console. The session ends after one hour at the latest and appears under **Native sessions**.

The OpenBao Agent signs in with the `approle` method at `mount_path = "auth/approle"` and can use only the paths and capabilities of its login. Its token ends after at most five minutes, and the Agent signs in again by itself. Set `remove_secret_id_file_after_reading = false` if the file with the SecretID is mounted read-only.

### Sign in from the command line

If your operator has turned on sign-in, you need no token from the console. With the same rights as for a CLI token, set the address and the namespace from **Connect** and sign in with your own account in the browser:

```sh
export BAO_ADDR=https://vault.example.net
export BAO_NAMESPACE=p-0123456789abcdef01234567-0123456789abcdef01234567
export BAO_TOKEN_PATH="$XDG_RUNTIME_DIR/bao-token"
bao login -method=oidc > /dev/null               # reads only
bao login -method=oidc role=writer > /dev/null   # instead, if you may write and need to
```

The command opens the browser and waits at `http://localhost:8250`, so the browser must run on the same computer. Where it cannot, paste a CLI token. A token from a sign-in lasts at most one hour and never administers Vault. It counts as one of your five open tokens. Each sign-in works once: if it is refused, start it again. It appears under **Native sessions**; end it yourself with `bao token revoke -self`. If the sign-in answers `404`, ask your operator: it is probably not turned on.

## Grant a workload access

In **Application logins**, choose **List application logins**. The list shows names, grant targets, generated policies, states and expiry, not passwords or SecretIDs. Vault administrators can inspect and revoke logins even when creation is unavailable. A new grant also requires Vault read and project cloud API access, a verified workload endpoint, and permission to issue new logins in this location. If the API cannot confirm those conditions, the console offers no create action.

Choose **Refresh logins** to check expiry. The list flags active logins with 14 days or less remaining, then shows a single urgent warning during the last 24 hours. If the creator leaves the organization, the login still works for the project and the list flags it for rotation.

If your operator has set up a mail server, every project member who administers Vault also gets a mail 14 days and again 1 day before a login expires. The mail names the project, the login and its expiry, never the secret path or a credential. A login issued for 14 days or less is announced within the hour. No mail is sent about a login you revoked before then, or one that a project transfer blocked. Without a mail server, set a reminder of your own.

Before expiry, [replace the credential](#replace-the-credential-of-a-workload). A login for a Kubernetes service account has no credential to replace: create another login under a new name, update the workload, verify that it can read the secret, then revoke the old login.

1. Have the workload’s secret store ready. Choose **New application login…**, enter a unique name, choose an expiry (90 days by default, 1–365), and choose the narrowest target and capabilities:
   - **Exact KV path:** read or update one existing secret. This never lets the workload list sibling names.
   - **KV directory prefix:** read or update descendant secrets, or list starting at the named directory. Enter the prefix without a trailing slash. The grant covers later descendants, not the parent directory or a secret at the prefix itself.
   - **Named Transit key:** encrypt or decrypt with one existing key. The grant does not allow key management.

   Update and encrypt require Vault write access. Updates require the current version as CAS and cannot create a secret.
2. Review the generated read-only policy, location and lifetime. Only **Confirm and issue credential** issues the login. Transfer the RoleID and SecretID to the workload’s secret store and record the address and the namespace. The console hides them after 30 seconds or when you leave. Do not put either ID in a URL, terminal history, logs, source control or an image. Then set up [a pod](#read-a-secret-in-a-pod) or [a Linux service](#read-a-secret-in-a-linux-service).
3. If the credential is lost, or creation was not confirmed, **list the logins first**. Find the affected login by name and path, choose **Revoke**, and confirm. Check the list again before you issue another credential. There is no action to show an existing SecretID again. Revocation stops future access, not copies of values the workload already read.

### Read a secret in a pod

The OpenBao Agent runs beside your application. It signs in with the two IDs, writes the field `password` of `shop/db` to a volume in memory and keeps that file current. Your application reads only that file: it never sees the IDs or a token.

1. Save the two IDs in files that only you can read. Paste each one and press Ctrl+D:

   ```sh
   umask 077 && mkdir -p "$XDG_RUNTIME_DIR/shop-vault" && cd "$XDG_RUNTIME_DIR/shop-vault"
   cat > role_id
   cat > secret_id
   kubectl -n shop create secret generic shop-vault-login --from-file=role_id --from-file=secret_id
   rm role_id secret_id
   ```

2. Replace the address, the namespace, the path and the field, then apply this manifest. It holds no credential. Kubernetes 1.29 or later is needed.

   ```yaml
   apiVersion: v1
   kind: ConfigMap
   metadata:
     name: shop-vault-agent
     namespace: shop
   data:
     agent.hcl: |
       vault {
         address = "https://vault.example.net"
       }
       auto_auth {
         method "approle" {
           mount_path = "auth/approle"
           namespace  = "p-0123456789abcdef01234567-0123456789abcdef01234567"   # not in "vault": it is ignored there
           config = {
             role_id_file_path                   = "/vault/login/role_id"
             secret_id_file_path                 = "/vault/login/secret_id"
             remove_secret_id_file_after_reading = false
           }
         }
       }
       template_config {
         static_secret_render_interval = "5m"
       }
       template {
         contents             = "{{ with secret \"secret/data/shop/db\" }}{{ .Data.data.password }}{{ end }}"
         destination          = "/vault/secrets/password"
         error_on_missing_key = true
         perms                = "0440"
       }
   ---
   apiVersion: v1
   kind: Pod
   metadata:
     name: shop
     namespace: shop
   spec:
     automountServiceAccountToken: false
     securityContext:
       runAsNonRoot: true
       fsGroup: 1000
       seccompProfile:
         type: RuntimeDefault
     initContainers:
       - name: vault-agent
         image: docker.io/openbao/openbao:2.7.4
         restartPolicy: Always        # keeps running beside the application
         command: ["bao", "agent", "-config=/vault/agent/agent.hcl"]
         startupProbe:                # the application starts once the file is there
           exec:
             command: ["test", "-s", "/vault/secrets/password"]
           periodSeconds: 2
           failureThreshold: 60
         securityContext:
           runAsUser: 100
           runAsGroup: 1000
           allowPrivilegeEscalation: false
           readOnlyRootFilesystem: true
           capabilities:
             drop: ["ALL"]
         volumeMounts:
           - name: agent
             mountPath: /vault/agent
             readOnly: true
           - name: login
             mountPath: /vault/login
             readOnly: true
           - name: secrets
             mountPath: /vault/secrets
     containers:
       - name: shop
         image: registry.example.net/shop:1.0
         securityContext:
           runAsUser: 10001
           allowPrivilegeEscalation: false
           capabilities:
             drop: ["ALL"]
         volumeMounts:
           - name: secrets
             mountPath: /vault/secrets
             readOnly: true
     volumes:
       - name: agent
         configMap:
           name: shop-vault-agent
       - name: login
         secret:
           secretName: shop-vault-login
           defaultMode: 0440
       - name: secrets
         emptyDir:
           medium: Memory
           sizeLimit: 1Mi
   ```

3. Let the application read `/vault/secrets/password` when it opens a connection, and read it again when a login fails. The file changes at most about five minutes after you save a new version. An environment variable would keep the old value until the pod restarts.

After you [replace the credential](#replace-the-credential-of-a-workload), save the new IDs in files as in step 1 and update the Secret. The Agent uses them at its next sign-in, which is at most a few minutes later:

```sh
kubectl -n shop create secret generic shop-vault-login --from-file=role_id --from-file=secret_id \
  --dry-run=client -o yaml | kubectl replace -f -
```

Do not mount the IDs with `subPath`: such a mount is never updated.

### Read a secret in a Linux service

For a server that you manage yourself. ProxCloud installs nothing in it. Install [OpenBao](https://openbao.org/downloads/) 2.7, then use a system account that only the Agent has:

```sh
sudo useradd --system --user-group --shell /usr/sbin/nologin shop-vault
sudo install -d -o root -g shop-vault -m 0750 /etc/shop-vault
sudo install -o shop-vault -g shop-vault -m 0600 /dev/null /etc/shop-vault/role_id
sudo install -o shop-vault -g shop-vault -m 0600 /dev/null /etc/shop-vault/secret_id
sudo tee /etc/shop-vault/role_id > /dev/null      # paste the RoleID, then Enter and Ctrl+D
sudo tee /etc/shop-vault/secret_id > /dev/null    # paste the SecretID, then Enter and Ctrl+D
sudo chmod 0400 /etc/shop-vault/role_id /etc/shop-vault/secret_id
```

`/etc/shop-vault/agent.hcl`, with your address, namespace, path and field:

```hcl
vault {
  address = "https://vault.example.net"
}
auto_auth {
  method "approle" {
    mount_path = "auth/approle"
    namespace  = "p-0123456789abcdef01234567-0123456789abcdef01234567"   # not in "vault": it is ignored there
    config = {
      role_id_file_path                   = "/etc/shop-vault/role_id"
      secret_id_file_path                 = "/etc/shop-vault/secret_id"
      remove_secret_id_file_after_reading = false
    }
  }
}
template_config {
  static_secret_render_interval = "5m"
}
template {
  contents             = "{{ with secret \"secret/data/shop/db\" }}{{ .Data.data.password }}{{ end }}"
  destination          = "/run/shop-vault/password"
  error_on_missing_key = true
  perms                = "0440"
}
```

`/etc/systemd/system/shop-vault.service` runs the Agent. `/run` is in memory, and only the group `shop`, the one of your service, can read the file there:

```ini
[Unit]
Description=OpenBao Agent for shop
Wants=network-online.target
After=network-online.target

[Service]
User=shop-vault
Group=shop
SupplementaryGroups=shop-vault
RuntimeDirectory=shop-vault
RuntimeDirectoryMode=0750
RuntimeDirectoryPreserve=restart
UMask=0027
ExecStart=/usr/bin/bao agent -config=/etc/shop-vault/agent.hcl
Restart=on-failure
RestartSec=10
NoNewPrivileges=true
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
```

Two more units reload your service when the file changes, so the Agent needs no right to do that. `/etc/systemd/system/shop-reload.path`:

```ini
[Path]
PathChanged=/run/shop-vault/password

[Install]
WantedBy=multi-user.target
```

`/etc/systemd/system/shop-reload.service`:

```ini
[Service]
Type=oneshot
ExecStart=/usr/bin/systemctl try-reload-or-restart shop.service
```

Start them with `sudo systemctl daemon-reload && sudo systemctl enable --now shop-reload.path shop-vault.service`. After you replace the credential, write the two files again; the Agent reads them at its next sign-in.

### If the Agent cannot read

- **403 at the sign-in:** the login expired, was revoked or replaced, or the namespace is wrong. Look at the login list.
- **403 at the read:** the login does not grant reading this path. Look at its target and capabilities in the login list.
- **404 at the read:** the current version is deleted.
- **429 or 503:** too many requests, or Vault is unavailable for a moment. A `503` with `this vault takes no new data at the moment` is only for changes: reads go on. The Agent waits and tries again, and the file keeps its last value.

A program can also do without the Agent: send the two IDs as `role_id` and `secret_id` in a JSON body to `POST /v1/auth/approle/login`, then the token in `X-Vault-Token` to `GET /v1/secret/data/shop/db`. Both requests need `X-Vault-Namespace`. The fields are in `data.data`. Sign in again when the token ends, wait longer after each 429 or 503, and never log a request or an answer.

### Use a Kubernetes service account instead

For a workload in a managed Kubernetes cluster of this project, choose **Kubernetes service account** under **The workload signs in with**. Pick the cluster and enter the namespace and the service account. The cluster must be in the location of the Vault, and the namespace and the account must exist. You also need the right to manage cloud resources; without it the option is off.

No SecretID is issued. The login list shows the role, the audience and the Vault namespace that the workload needs. Anyone who can use the account gets the granted capabilities, so give each workload its own account. If the cluster, the namespace or the account is deleted and made again, revoke the login and create a new one.

The workload logs in at the address under **Connect**, with the Kubernetes login that Vault and OpenBao clients have:

- mount `kubernetes` and the role from the list
- the Vault namespace from the list
- a token of the service account whose only audience is the one from the list. Request it through a projected volume or the TokenRequest API. The default token of a pod is refused

The answer is a token for at most five minutes with the granted capabilities. It cannot be renewed, so the client logs in again when it ends. Each login asks your cluster whether the service account token is still valid. A deleted service account stops at the next login; to stop access at once, revoke the login.

### Sync fields to a Kubernetes Secret

This is available only for a login with **Exact KV path** and **read**. Other grants have no fields input and no YAML.

Ask your cluster operator to install External Secrets Operator (ESO) with the `external-secrets.io/v1` APIs and allow its controller to request a token for your dedicated service account. It must be able to reach the Vault HTTPS endpoint.

1. When creating the Kubernetes login above, enter **External Secrets Operator fields** as names separated by commas, for example `username,password`. Blank means the field `value`. Each name becomes a key in the Kubernetes Secret. Never enter the values here. The account can still read the whole Vault path.
2. Choose **Review grant**, then **Confirm access**. Choose **Download ESO YAML** before refreshing or leaving. The file contains a `SecretStore` and an `ExternalSecret`, not credentials. No resources have been applied.
3. Check the endpoint and namespace. In the enrolled cluster, check that neither object nor the target Secret already exists under the generated name `proxcloud-vault-<login ID>`. Apply the downloaded file with `kubectl apply -f vault-eso.yaml`. Wait for both objects to report `Ready` before mounting the Secret of the same name.

ESO checks the latest version every minute. Reload your workload after changes. Before expiry, create a new login, apply its YAML and switch to the new Secret. Revoke the old login and remove its `ExternalSecret` and `SecretStore`. Check that the old Secret is gone and delete any remaining copy you own. Revocation does not erase copied values.

## Replace the credential of a workload

In **Application logins**, choose **Replace…** beside an active login with a SecretID. Set how long the old credential continues to work, from 0 to 24 hours, then choose **Confirm and issue credential**. You receive a new RoleID and SecretID once, for the same name, path and lifetime. The replacement does not use another of the 20 logins.

Save both new IDs in the workload’s secret store (the [pod](#read-a-secret-in-a-pod) and [Linux service](#read-a-secret-in-a-linux-service) samples read them again by themselves; restart or reload any other workload), and check **Last used** on the new login. The old login shows the time when it stops. Then the old credential and its sessions stop, whether the workload changed or not. An overlap never extends the expiry that the old credential had. With 0 hours, the old credential stops immediately. To end an overlap early, revoke the old login.

You can replace a login again when its old credential has stopped. If you lose the new credential, revoke the new login and create one under another name before the old one stops.

## Revoke one native session

With Vault administration access, choose **Native sessions → List native sessions**. The list shows unexpired tokens for this location by user subject or application login ID, with the session ID and expiry. It never displays tokens. Human and application sessions share 100 slots.

Choose **Revoke…** beside the session and confirm. This stops that token, not the login or other sessions. To prevent a workload from signing in again, revoke its application login instead. If the operation is interrupted, refresh the list. **Blocked** means access has already stopped. Maintenance retries cleanup, or you can choose **Retry cleanup…**.

## Remove a Vault

**Remove Vault** is offered to people who hold both `vault:admin` and `project:cloud_resource:manage`. It shows how many secret paths and Transit keys are deleted. Copy what you still need first, and decrypt what you encrypted with these keys. Then choose **Remove Vault…**, type the project name and choose **Confirm removal**.

All logins and sessions end at once, and this cannot be cancelled. ProxCloud takes a last backup if the Vault held data and then deletes it. This takes a few minutes; **Check status** shows when it is done. Afterwards you can enable an empty Vault again. If the numbers changed meanwhile, the request is refused: check the status and look again.

A location that is attached but was never enabled has **Detach Vault…** instead. It deletes nothing, and only your operator can attach the location again. A setup that did not finish, or a Vault in a location that your operator has switched off, still has **Remove Vault…**.

**When you delete the project**, its Vault goes with it. The dialog names the secrets and keys that are lost and asks once more. With **Schedule deletion** the data is kept for five minutes. Cancelling within that time keeps the data, but the application logins from before stay closed: issue new ones.

**When the project moves to another organization**, the data stays in place. Every session ends and every application login is revoked. A Vault administrator of the new organization issues new logins.

## What Managed Vault costs

If your operator charges for Managed Vault, you pay an hourly rate for each secret path and each Transit key. Versions, requests and key rotations cost nothing extra.

Only completed clock hours (UTC) are billed. The hour in which the project is suspended, moved to another billing profile or deleted is free, and so is the hour in which Vault is removed. Completed hours that were already recorded stay on the bill of the billing profile that paid for the project at that time.
