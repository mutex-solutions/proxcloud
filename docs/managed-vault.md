# Managed Vault operator guide

Managed Vault is off by default. The operator prepares a regional OpenBao service, publishes a **private** provider, and attaches it explicitly to each project. The customer then enables a namespace in that location. These are separate actions; attaching a provider does not create data or start billing.

**Availability:** The platform BOM pins the Vault chart from 0.20.0 on (chart 0.5.2). A platform that an earlier release installed has no Vault until you [upgrade it](managed-services.md#how-to-upgrade); until then the first action below answers `409`. After that the actions below lead from the preparation to the publication, and [the status](#vault-status) tells where a site stands. A rendered chart, a Pending PVC or a successful Bao health check is not a ready Vault. Three voters are only for a new installation on three Proxmox hosts, never an upgrade path from one ([details](managed-vault-raft-claim.md#three-voters)). A one-voter deployment has no failover: restarting the voter interrupts service. New secret reads also stop if the portal is unavailable, even if Bao is healthy.

| Action | Stays unavailable while |
| --- | --- |
| Any operator action (`403`) | The caller is not in an interactive operator session, or lacks service management permission (attach also needs project update). |
| Any operator action (`503`) | Maintenance is off or audit is unavailable. |
| Prepare the namespace (`409`) | The installed BOM has no Vault pin, the installation is not ready or its `rev` is old, a run is active, a Vault namespace or volume exists, the address is taken, no `system` node is free, the internal store is distributed (the answer says so), or it has too little room. |
| Prepare the claim (`409`) | The phase is not `namespace_prepared`, or `rev`, `operation` or `namespaceUid` differ from the saved ones. |
| Abandon (`409`) | The Vault was published, bound to a project or put into recovery, `rev` is old, or something in its namespace was not made by this onboarding. |
| Recovery kit, snapshot or export (`409`) | The step before it is not done, another Vault operation or platform run holds the installation, or the continuity storage is not open. The answer and [the status](#vault-status) say which. |
| Publish (`409`) | The voter and seal are not recorded, the independent continuity mount is missing or disagrees, or custody, audit, the first snapshot or storage headroom is not verified. |
| Attach (`409`) | Vault is not published, a publication check fails now, or the project is disabled, belongs to another organization or lacks this Proxmox location. |
| Customer enable (`canEnable: false` or the overview fails) | The SSO guard is off, the customer lacks a permission, the backup is stale, or headroom is short. |
| Application login | The workload edge is not enrolled, or its listener is off. |

**In the console:** the section **Managed Vault** of **System → Managed services** has every action of this guide: preparation, disk claim, voters, recovery kit, snapshot, export, workload edge, publication, price and attachment, the [restart of three voters](#three-voters), a [recovery case](managed-vault-recovery-fence.md#restore-a-snapshot-on-a-new-disk) and the way [out of service](#remove-a-platform-that-has-a-vault) before a Remove. It shows the step that is open now, fills in the revision and the recorded IDs, and asks for a typed phrase before a step that cannot be undone. After a step, an upload or a download that failed, or a change made elsewhere, it opens the next step only when you have read the status again. While the installed release has no Vault chart, it says so. The requests below are for the API.

## 1. Check the site

- Start with a **ready, portal-managed Proxmox installation** in the intended location, with no active run or target BOM. Enable `PROXCLOUD_PLATFORM_ENABLED=true` and leave maintenance enabled (`api.jobs.maintenanceEnabled` on Helm, `PROXCLOUD_JOBS_MAINTENANCE_ENABLED` on the API). Keep a protected `PROXCLOUD_ENCRYPTION_DEFAULT_KEY` of at least 32 bytes and a separate recovery copy of it; the portal needs it to seal the installation key. Use **System → Managed services → Check** for the base platform checks; once the release has Vault, its row `vault-site` names what is missing of the three conditions below: the platform release, the store and the SSO guard. Vault itself uses the dedicated preparation actions below, not a normal **Apply**.
- The **installed platform release** must have Vault. An update of the portal does not change it: run the [platform upgrade](managed-services.md#how-to-upgrade) as well.
- Use the [managed internal object store](managed-object-storage.md), already bootstrapped, in mode `standalone` and with readable volume usage. A [distributed store](managed-object-storage.md#distributed-rustfs-on-four-hosts) on four hosts is refused: its usable free space is not measured. Vault will not enable the store for you or use the public tenant S3 endpoint. Backups go to internal TLS port `9444` under separate writer and verification identities. The requested budget must fit after the WAL reserve and 15% free-space floor, with room for at least four six-hourly snapshots and two extra copies for an upload and a pre-change snapshot. An unreadable store, unsupported topology or insufficient space stops preparation. A space check does not reserve capacity against concurrent database writes.
- Configure the [organization SSO guard](auth.md#per-organization-sso-guard) on the customer realm (`auth.sso.enabled` with the Keycloak service credential on Helm, `PROXCLOUD_SSO_KC_CLIENT_SECRET` on other installs). This holds for every site, also when customers use only the console or application logins: without the guard each Vault request of a customer answers `503`. Vault requires the customer issuer, console client and SSO scope; stale rules that cannot be refreshed, the wrong issuer or a noninteractive credential do not substitute for a signed-in customer session. This is the portal guard, not native OpenBao OIDC.
- Plan a schedulable `system` node with at least 1,280 MiB for the one voter and its private edge, plus 128 MiB for the optional workload edge, beyond existing workloads. They request 600m of CPU, and 100m more with the workload edge. Besides that, one `system` machine must keep 110m of CPU and 256 MiB free for the pods that a [platform upgrade](managed-services.md#how-to-upgrade) starts beside the running ones; the preparation is refused without it and says how much is missing. Use the [Vault chart contract](../deploy/charts/proxcloud-vault/README.md#installation-contract) for the private TLS and storage layout. The installed BOM must pin the Vault chart by digest. Do not add an ad hoc BOM entry or install the render example to bypass site checks.

## 2. Prepare the namespace and claim

The operator actions use an interactive session with service management permission. Read `GET /api/v1/admin/platform/installations/{id}` first and reuse its current `data.rev` in the next request. The IDs, revision, addresses and domain below are examples; replace them with the intended installation and site inputs.

`POST /api/v1/admin/platform/installations/{id}/vault/prepare`:

```json
{
  "rev": 7,
  "confirm": "PREPARE FRESH VAULT pi-1234abcd",
  "vault": {
    "enabled": true,
    "host": "vault.example.invalid",
    "address": "192.0.2.10",
    "portalSources": ["192.0.2.20/32"],
    "replicas": 1,
    "sizeGiB": 16,
    "snapshotBudgetGiB": 128
  }
}
```

`host` is the dedicated TLS name (`privateHost` in the chart), and `address` is the free workload MetalLB IPv4 address used for **portal-to-Bao** mTLS on port `9445`. `portalSources` lists distinct portal egress IPv4 `/32`s within the object-store admin fence and outside the MetalLB pool. The portal pins the private IP and verifies the TLS name; the private port never serves tenant traffic. `replicas` is 1; 3 only [prepares](managed-vault-raft-claim.md#three-voters) three voters. `sizeGiB` is 16–4096 GiB per voter. `snapshotBudgetGiB` is a backup budget, not a chart volume size. It must hold six full copies of the Raft disk (a copy counts as 78 GiB at most) plus everything the internal store already holds, database backups included. The free space of the store must hold the same six copies after 15% and the WAL reserve (10% of the store, at least 4 GiB) are set aside. For a 16 GiB Raft disk that is 96 GiB: use a budget above that and an internal store larger than 128 GiB. No secret material goes into this request.

For a certificate source that the portal keeps for the public host, also add `vault.tls` to this request and name its Secret in `vault.native.publicCertificateSecret`. Neither can be changed after the namespace is prepared. Send the certificate or DNS token **between** the two preparation actions: see [public TLS and sign-in](managed-vault-public-tls.md#public-certificate).

The action checks the installed pin, address, placement and backup headroom, refuses existing or unverified resources, and creates **only** the private namespace. After `namespace_prepared`, refresh the installation. Send the new `data.rev`, with `operation` and `namespaceUid` from `data.status.vault.onboarding`, to `POST …/vault/prepare-claim`:

```json
{
  "rev": 8,
  "operation": "11111111-1111-4111-8111-111111111111",
  "namespaceUid": "22222222-2222-4222-8222-222222222222",
  "confirm": "PREPARE RAFT CLAIM pi-1234abcd 11111111-1111-4111-8111-111111111111"
}
```

A `204` records a Pending claim; it does not allocate or prove ownership of a Raft disk. After `409`, timeout or lost response, check the saved phase before doing anything else. Do not delete or adopt an object to clear an ambiguous operation. As long as the Vault is not published, `POST …/vault/abandon` takes the onboarding back, with its disk, and frees the installation for other changes: see [Abandon an onboarding](managed-vault-raft-claim.md#abandon-an-onboarding).

The [Raft claim procedure](managed-vault-raft-claim.md) explains what the two checkpoints prove. Then send `{"operation": "<the same ID>"}` to `POST …/vault/continue` until its `phase` is `awaiting_custody`. It starts the voter, records its disk, stores the portal's login, makes the backup bucket and writes the first journal record. While it waits, `waiting` says for what; in the phase `enrolling` it names the IDs for the [continuity scope](vault-continuity.md#first-enrollment-only), which only the operator can make. Do not schedule a voter, supply a bootstrap file or mount the seal by hand.

### Settings and Apply with a recorded Vault

From the first action above until the onboarding phase is `running` or later, no settings are saved and no **Apply** starts, apart from the [placement repair](managed-vault-raft-claim.md). The `409 vault_preserved` names the phase and the action that goes on. With [three voters](managed-vault-raft-claim.md#three-voters) the phase `joining_voters` holds the platform too, until the third one is recorded. Once every voter runs, both work again, also after an Apply that failed. The run renders Vault from its record and keeps its seal, provider and disk. These limits stay:

- `spec.vault` cannot change. A save that leaves the block out keeps it.
- The `system` group must keep a machine on each node that holds a Vault disk. With three voters it must keep three machines on three Proxmox hosts, also as the autoscaler's minimum.
- A save or an Apply with `deleteData` is refused, and so is any save or run while a recovery case is open. A **Remove** needs [the steps below](#remove-a-platform-that-has-a-vault).
- Each Apply first compares the volumes in the namespace `vault` with the record. A second volume, a replaced one or a missing one stops the run before it changes anything. Only the disks that [recoveries](managed-vault-recovery-fence.md#restore-a-snapshot-on-a-new-disk) left there may stay next to the recorded ones. Do not delete the recorded volume to clear this.

Vault access for customers stays open during an Apply that stays on the installed release. It is closed during an upgrade, and after an Apply that failed until one succeeds.

### Vault status

`GET /api/v1/admin/platform/installations/{id}/vault` shows where the site stands: `phase`, and in `next` what it needs. It reads the saved records and the continuity storage only, so it also answers while the voter or the object store is down. The Check has the same in its row `vault`. After the onboarding the phases are:

| `phase` | What it needs |
| --- | --- |
| `awaiting_custody` | Download the recovery kit. |
| `awaiting_custody_answer` | Send the challenge from the kit within 24 hours. |
| `awaiting_snapshot` | The first verified snapshot: the maintenance job takes it, or `vault/snapshot`. |
| `ready` | Publish it. |
| `published` | Nothing, unless `next` says that the Vault [takes no new data](#a-request-is-refused). |
| `withdrawn` | Out of service for a Remove. `next` names the step that is missing. |
| `abandoning` | It is being deleted. Send `vault/abandon` again, or start the Remove again if a Remove began it. |
| `backup_stale` | A new snapshot; `backup.reason` says why the last one is late or failed. |
| `continuity_unavailable`, `maintenance_off` | The [continuity storage](vault-continuity.md#independent-online-anchor) or the maintenance jobs. |
| `journal_pending` | Nothing at first: the maintenance job repeats the open change of the revocation journal. |
| `recovery` | The [recovery procedure](managed-vault-recovery-fence.md#restore-a-snapshot-on-a-new-disk). `recovery` in the answer names its step. |
| `record_inconsistent` | Keep the disk. The saved record is missing or belongs to another voter, seal or disk. |

The answer also has the seal, cluster and disk IDs, the end of the [private certificates](#private-certificates), the snapshot times, sizes and copies, the recipient of the recovery kit and the size and SHA-256 of the last complete export. It has no key, login or challenge.

### A request is refused

When a check of the portal stops a Vault request, the log of the API has one warning with the check and what it read. It never names a secret or its path:

```
WARN vault: request refused installation=pi-1234abcd gate=record read="installation failed, Vault published"
```

The line has `installation`, or `project`, `service` and `action`. These values of `gate` stop **new data only**: the first enable, a new or changed secret or key, and a new application login. Reads go on. The console tells the customer "This Vault takes no new data at the moment", and the workload edge answers `503` with `this vault takes no new data at the moment`.

| `gate` | What to do |
| --- | --- |
| `backup` | The last snapshot failed or the last good one is older than six hours. The phase is `backup_stale`. Look at `backup.reason`, or take one with `vault/snapshot`. |
| `store_room` | The internal object store has too little free space for the snapshots, or its use could not be measured. |
| `raft_room` | The same for the disks of the voters. |
| `withdrawn` | The Vault is out of service for a Remove. |

For `store_room` and `raft_room` the Vault status has the last result in `noNewData` and in `next`, and the row `vault` of the Check is a warning, until a later request finds room. It is kept in the memory of the API process, so it is gone after a restart.

The use of a disk comes from the kubelet, which measures every one to two minutes. The portal accepts a measurement that is up to five minutes old and a node clock that is up to one minute ahead of its own. The line names both times. If the time of the measurement is later than the time of the portal, correct the clock of the node or of the portal. If it is much earlier, the kubelet of that node no longer measures: look at the node and at the pod that uses the claim.

All other values stop **every request**, reads included, and the customer gets a plain `503`:

| `gate` | What it means |
| --- | --- |
| `maintenance` | Vault maintenance is off in this API process (`PROXCLOUD_JOBS_MAINTENANCE_ENABLED=false`). |
| `binding` | The saved record of the project's Vault could not be read or belongs to another Vault. |
| `record`, `provider` | The installation or its Vault is in a state that does not serve customers, for example during an upgrade. Read the Vault status. |
| `continuity`, `journal` | The [continuity storage](vault-continuity.md#independent-online-anchor) or the revocation journal does not answer or does not match. |
| `last_snapshot` | The internal store does not have the last verified snapshot any more, or does not answer. |
| `voter`, `audit`, `provisioner`, `provisioner_login` | The active voter, its audit log or the login of the portal could not be verified. |
| `platform_run`, `site_lock`, `check_time` | An Apply or another Vault operation holds the site, or the checks took too long. Try again. |
| `organization_sign_in` | The [organization SSO guard](auth.md#per-organization-sso-guard) is not set up or its rules cannot be read. |
| `workload_edge` | The workload edge is not enrolled or has changed. Only application logins and the edge need it. |
| `namespace`, `inventory` | The saved record of the project's namespace could not be read or does not match. |

A removal that cannot go on logs `vault: removal not finished, retrying` with the project and the cause, and is tried again by itself.

### Three voters

`GET …/vault/voters` asks the platform cluster and the active voter now. For each voter it shows the machine, the Proxmox host of its disk, whether its pod is ready and it counts as a voter, whether the active one hears from it and it has caught up (`healthy`), and which one is active (`leader`). One of three voters may be down. If two are down, nothing answers: look at the pods in the namespace `vault`.

Three voters protect against the loss of a voter, not of everything that a request needs. Each customer request, reads included, still checks the [revocation journal and the last snapshot](vault-continuity.md#backups-during-normal-operation) in the internal object store, which runs on one machine. The portal also serves Vault from one API process. If the lost Proxmox host has one of these, Vault access stays closed until it is back, while the other two voters keep the data. Plan which host has the store and which one the portal, and do not promise customers access through the loss of any host.

**A lost voter cannot be replaced.** If one voter's disk is gone for good, for example with its Proxmox host, the other two keep serving, but this release has no action that gives the site a new third voter. From then on the loss of one more voter closes Vault, and a restart of the voters does not go on either. Do not delete the claim or the recorded disk to force a new voter: the site then no longer matches its record. Keep the snapshots and the exports current. The way back to three voters is [a restore on new disks](managed-vault-recovery-fence.md#three-voters): it closes Vault for every project, goes back to the chosen snapshot, and needs three working system hosts. Plan a maintenance window for it and take a new snapshot right before.

If an Apply changes the voter pod template, the voters keep the old one until they are restarted. The last stage of the run reports any voter still on the old template. `POST …/vault/voters/restart` does it, and in the console **Restart the voters**, which repeats the request and shows what it waits for. It needs an interactive operator. Each request makes at most one change and answers `{"phase": "restarting_voters", "waiting": ...}`. Send it again until the phase is `voters_current`:

1. If the last verified snapshot is older than an hour, or the object store no longer has that copy, it takes a new one first. Without it no voter is restarted.
2. It evicts one standby, which starts again on the new chart. If a drain takes another voter at the same moment, the disruption budget refuses this and the request waits. The next change waits until all three voters are healthy again.
3. When only the active voter is left, it hands over its role. It is restarted once another voter is active. During the handover Vault does not answer for a few seconds.
4. When all three run the new chart, it records the chart version. If the workload edge changed as well, renew its enrollment before applications can log in again.

If the first restarted voter does not come back, the other two go on serving and nothing more is restarted. Look at its pod and log. After an Apply that repairs the cause, delete only the pod of that voter, then go on with the requests.

**From chart 0.5.0 (0.20.0-rc.1) to 0.5.2.** The upgrade updates the voter configuration, but does not restart voters or the private edge. Until the voters take that configuration, OpenBao caps application logins with a SecretID at 32 days. Take a verified snapshot, upgrade, then in the same maintenance window:

- **Three voters:** use **Restart the voters** as above.
- **One voter:** delete the pod that the last stage of the run names, wait until it is ready, and start one more Apply. Vault does not answer for about a minute.

**From chart 0.5.1 to 0.5.2.** The voter configuration is unchanged, so neither the voters nor the private edge need a restart.

**On either path**, the upgrade replaces the public workload edge pod if it was enrolled. Its new configuration enforces the connection limit as soon as the new pod serves traffic. To restore workload access, [renew the enrollment](../deploy/charts/proxcloud-vault/README.md#enroll-or-renew-the-native-edge) with a fresh bundle name after the upgrade and any required voter restarts. The portal refuses workload requests until it verifies the new configuration and pod template.

### Private certificates

The voters, the private edge and the portal prove themselves to each other with certificates that the portal signed when Vault was set up. They last two years. When they have ended, the portal cannot reach Vault, and it is closed for every project. The data is not affected. Nothing renews them by itself, so do it in the last 60 days: from then on the row `vault` of the Check is a warning and names the date. The status has it as `certificates.expiresAt` all the time.

`POST …/vault/certificates/renew` renews all of them, in the console **Renew the certificates**. It needs an interactive operator and a platform whose last run has finished. Each request goes as far as it can and answers `{"phase": "renewing_certificates", "waiting": ...}`. Send it again until the phase is `certificates_current`; one more request after that starts another renewal.

1. It signs the new certificates with the authorities that the portal keeps sealed, and stores them before any of them leaves the portal. What trusts the old ones trusts the new ones too, so both work next to each other.
2. It writes them to the platform cluster and restarts the private edge.
3. It restarts the voters like [after a new chart](#three-voters): a snapshot first if the last one is older than an hour, then one voter at a time. A new chart that waits for this restart is taken too. **With one voter** Vault does not answer from the stop of its pod until it is ready again, about a minute: use a maintenance window.

The same request works when the certificates have ended already. Vault gives no snapshot then and does not say which voter is active, so the request goes by the pods that Kubernetes calls ready, and the disruption budget keeps two of three voters running. The hour of the renewal and the one next to it may not be charged.

A renewal and a [recovery case](managed-vault-recovery-fence.md#restore-a-snapshot-on-a-new-disk) do not run at the same time. With ended certificates no recovery can be opened: send one renewal request first, also when the voter is lost. It gives the portal its new certificate, and the recovery takes the rest along. Go on with the renewal when the case is finished.

The authorities last ten years, and no certificate outlives them. This action does not renew them. It does not touch the [certificate of the workload edge](../deploy/charts/proxcloud-vault/README.md#enroll-or-renew-the-native-edge) or the public one either.

## 3. Verify custody, continuity, backup and workload access

Publication requires the recorded workload and seal, the applied chart matching the installed pin, a writing audit device, confirmed custody, the independent continuity head and its matching journal, a verified snapshot and live storage headroom. None of these is established by a TLS health check alone.

- **Continuity:** Prepare the [independent mount and pinned domain](vault-continuity.md#independent-online-anchor) using `PROXCLOUD_VAULT_CONTINUITY_DIR` and `PROXCLOUD_VAULT_CONTINUITY_DOMAIN`. This implementation supports one serving API process on an independently attached ext4/XFS filesystem. Do not use a shared mount or take it in the same rollback set as the portal database or backup store. [First enrollment](vault-continuity.md#first-enrollment-only) requires the recorded private workload and seal IDs, before journal genesis. Do not run it on a pending claim or recreate the mount's marker on an existing site.
- **Custody:** [Take the recovery kit](#take-the-recovery-kit) and confirm it. Keep the kit outside the site and separate from the snapshot and portal database backups. Keep cluster backups that contain the mounted seal as carefully as the kit itself. If all matching seal copies are lost, a snapshot cannot recover the data.
- **First snapshot:** The maintenance path must verify the stored object version, length and checksum on readback before a snapshot can count. A first verified snapshot must exist before publication. The maintenance job takes it within 15 minutes after the kit is confirmed. To take one now, send `POST …/vault/snapshot` without a body: `200` when it is done, `202` while it still runs, and the status shows how it ends. See [snapshot scheduling and stale-copy behavior](vault-continuity.md#backups-during-normal-operation). No verified snapshot means no publication; stale or interrupted backups can block new enables and writes even when existing reads are still allowed.
- **Optional workload edge:** To select it during preparation, add `vault.native` with `publicAddress`, `portalAddress`, `portalHost`, `publicCertificateSecret`, `edgeClientTrustSecret` and `tlsSecret` ([field contract](api.md#managed-vault-preparation)). Point workload DNS for `vault.host` at the separate free public VIP and use a publicly trusted certificate for that name. The edge targets the dedicated, privately routed portal listener on `9446`. [Make its certificates](#make-the-edge-identity) first. Use [`api.vaultNative`](../deploy/charts/proxcloud/README.md#optional-private-listener-for-enrolled-vault-edges) on Helm or `PROXCLOUD_VAULT_NATIVE_ADDR` with `PROXCLOUD_VAULT_NATIVE_TLS_CERT`, `PROXCLOUD_VAULT_NATIVE_TLS_KEY` and `PROXCLOUD_VAULT_NATIVE_CLIENT_CA_FILE` pointing to mounted files. Do not place this listener on general API ingress. The [workload edge chart values](../deploy/charts/proxcloud-vault/README.md#separate-workload-edge-off-by-default) are not enrollment: without the recorded TLS leaf, object identities and verified template, AppRole creation and native requests remain unavailable. Once the voter runs, [enroll the edge](../deploy/charts/proxcloud-vault/README.md#enroll-or-renew-the-native-edge) from the public certificate Secret you named; [the portal can prepare that Secret](managed-vault-public-tls.md#public-certificate).

From chart `0.5.2`, the public workload edge accepts up to 64 simultaneous connections per source
IPv4 address out of 256 total. Clients behind the same NAT share those 64 connections. The private
edge is unchanged. For an existing enrollment, see the [upgrade and renewal steps](#three-voters).

### Make the edge identity

Do this once for each portal, before the first enrollment. It makes the authority that signs the edge's client certificate, and the authority and certificate of the portal listener. Work in an empty private directory on a trusted machine. Use the names of your `vault.native` block for `PORTAL_HOST` (`portalHost`) and `TRUST` (`edgeClientTrustSecret`), and the [seed kubeconfig](managed-services.md#after-the-install) for `kubectl`.

```sh
umask 077
PORTAL_HOST=vault-portal.example.invalid TRUST=vault-edge-trust
new() { openssl req "$@" -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes; }
CA_USE='keyUsage=critical,keyCertSign,cRLSign'
new -x509 -days 3650 -addext "$CA_USE" -subj "/CN=Vault edge client CA" -keyout edge-client-ca.key -out edge-client-ca.crt
new -x509 -days 3650 -addext "$CA_USE" -subj "/CN=Vault portal CA" -keyout portal-ca.key -out portal-ca.crt
new -subj "/CN=Vault portal listener" -keyout tls.key -out portal.csr
printf 'subjectAltName=DNS:%s\nextendedKeyUsage=serverAuth\n' "$PORTAL_HOST" > portal.ext
openssl x509 -req -in portal.csr -CA portal-ca.crt -CAkey portal-ca.key -CAcreateserial -days 730 -extfile portal.ext -out tls.crt
kubectl --kubeconfig seed.kubeconfig -n pc-platform create secret generic "$TRUST" \
  --from-file=edge-client-ca.crt --from-file=edge-client-ca.key --from-file=portal-ca.crt
```

A second installation with a workload edge gets the same Secret on its own seed. Give the portal listener only `tls.crt`, `tls.key` and `edge-client-ca.crt`: as the [Secret of the portal chart](../deploy/charts/proxcloud/README.md#optional-private-listener-for-enrolled-vault-edges), or in the [TLS directory on Compose](../deploy/compose/README.md#managed-vault). Then restart the portal. Keep a copy of both `*-ca.key` files offline and delete the directory. The listener certificate lasts two years: sign the next one with the same portal CA, and the edge needs no new enrollment for it.

### Take the recovery kit

The kit is one file, encrypted to an OpenPGP key of yours. It holds the static seal key and the break-glass login. Without the seal key no snapshot can be opened, so take the kit before anything else. The portal makes it from its own sealed records; no request can name a login or a key. Both requests need an interactive operator session with service management permission.

1. Make the OpenPGP key on a machine outside the site and compare its **full** fingerprint there.
2. Download the kit:

   ```sh
   VAULT=https://portal.example.invalid/api/v1/admin/platform/installations/pi-1234abcd/vault
   jq -n --rawfile key recipient.asc --arg fpr "$FINGERPRINT" '{recipient: $key, fingerprint: $fpr}' |
     curl -fS -H "Authorization: Bearer $OPERATOR_TOKEN" -H 'Content-Type: application/json' \
       --data-binary @- -o vault-recovery-kit.pgp "$VAULT/custody"
   ```

3. Outside the site, open it with `gpg --decrypt vault-recovery-kit.pgp` and send only the value of `challenge`, within 24 hours, as `answer` to `POST …/vault/custody/confirm`.

The confirmation removes the break-glass login from the portal, so from then on the kit is the only place that has it and no second kit can be made. If the file is lost **before** the confirmation, send the first request again with `confirm` set to `REPLACE RECOVERY KIT <installation ID>`. The answer of the older file is then refused.

## 4. Publish, price and attach

Use the installation API only after the live gates above pass. The same interactive service manager submits `POST …/vault/publish` with `{"rev":9,"confirm":"PUBLISH pi-1234abcd"}`, using the current revision. It returns `data.serviceId`. Verify `data.status.providers.vault` on a fresh installation read. Publication does not mark the provider public or attach it to any project.

If you intend to charge, explicitly set `PROXCLOUD_VAULT_METERING_ENABLED=true` (`api.extraEnv` on Helm, [`portal_values`](install.md#more-portal-settings) with the installer, `VAULT_METERING_ENABLED=true` in `.env` on Compose) with native billing (`PROXCLOUD_BILLING_PROVIDER=native`), platform and maintenance enabled. Scheduled charging also needs `PROXCLOUD_JOBS_SCHEDULER_ENABLED=true` (`api.jobs.schedulerEnabled`); the snapshot job does not depend on the charge scheduler. Do not enable the global charge scheduler just to take backups. While metering is off, nothing is charged whatever the rate, and the pricing section says so (`data.metering` of [the status](#vault-status)). If it is on and cannot run, the API's log names the settings it needs. On the published installation use **Managed Vault pricing** to review or add one applicable public rule. Enter both amounts in the billing currency per 730-hour month, one per secret path and one per Transit key; zero is valid. The rule uses hourly `secret_count` and `key_count`. It does not count versions, fields or rotations as more paths or keys. A missing rule does not invent a price. Resolve overlapping rates before opting in to billing.

The price form uses the [effective base currency](billing.md#tax-rates-and-currencies), even when the
editable billing configuration shows a different code. An enabled legacy scoped plan already assigned
to a profile can also supply the one applicable Vault rule. No reassignment is needed after upgrade.
Only completed hours with matching observations of the new rule are charged; earlier hours are not
backfilled. Removing and reassigning the plan or re-enabling it breaks continuity.

Attach needs project-update permission as well. The enabled project and organization must match and the project must already have the installation's Proxmox location attached. Fetch the latest installation revision and call `POST …/vault/attach`:

```json
{
  "rev": 10,
  "confirm": "ATTACH pi-1234abcd TO 0123456789abcdef01234567",
  "projectId": "0123456789abcdef01234567",
  "organizationId": "fedcba9876543210fedcba98"
}
```

Both actions recheck the same live publication evidence. For `409`, refresh the installation and project and resolve the failed prerequisite rather than retrying blindly or editing the provider directly.

## 5. Customer enable and clients

In the customer console select the attached location in **Platform → Managed Vault**. **Enable for project…** requires an interactive user with `vault:admin` and `project:cloud_resource:manage`. It appears only when the overview for the exact Vault `serviceId` and Proxmox `location` returns `canEnable: true`. The matching [project API](api.md#managed-vault-setup) accepts an empty JSON object (`{}`) on `POST /api/v1/project/{id}/vault/enable` with those query parameters. The namespace must be `ready` before data operations. If setup is pending, use **Check Vault status** and resume only when offered; never create a namespace by hand.

- **Overview:** Everybody who sees the project's cloud resources sees the price, the limits, the time of the last usage measurement and of the last backup, and a warning for a single voter. "No price applies" means that no rule or more than one rule matches the billing profile. "Not yet" under **Usage measured** means that metering is off or has not run since the namespace was made. The address, the namespace and **Get a CLI token** are under **Connect**, for people with `vault:read` and `project:cloud_resource:api_access`. If nobody sees **Connect**, the workload edge is not verified: check its [enrolment](../deploy/charts/proxcloud-vault/README.md#enroll-or-renew-the-native-edge).
- **Console:** [The customer guide](../web/client/src/docs/content/guides/vault.md) covers KV versions, Transit keys and scoped workload grants. Ordinary project membership or a generic permission wildcard does not confer Vault rights. Workload login and data access require the verified native edge and a current project grant.
- **OpenBao Agent and command line:** Clients use `https://<vault.host>` and the namespace of the project. The customer guide has a complete pod and a complete Linux service with the Agent. The Agent takes the namespace from `auto_auth.method`, not from the section `vault`. The edge and the portal accept only the [listed requests](api.md#managed-vault-workload-endpoint): AppRole login, the login of an enrolled Kubernetes service account, the sign-in of a person, KV reads, directory listing, CAS updates and Transit operations within the generated workload grant. Only a person can list the mount root, view version history, create secrets or delete and undelete versions. `bao login`, `bao login -method=oidc`, `bao kv get`, `bao kv list`, `bao kv metadata get`, `bao kv put -cas=N`, `bao kv delete -versions=N`, `bao kv undelete -versions=N`, `bao write transit/encrypt/KEY`, `bao write transit/decrypt/KEY`, `bao token lookup`, `bao token capabilities` and `bao token revoke -self` work. Changes pass the same checks, limits and audit as the console. Permanent deletion, key management and token renewal answer `404`. After an update of the edge chart, [renew the edge](../deploy/charts/proxcloud-vault/README.md#enroll-or-renew-the-native-edge): the portal refuses native requests while the edge runs another route list.
- **Native request capacity:** Each API replica lets up to four native requests per binding hold or wait for the project lock at once.
  Additional requests that pass the shared project rate limit wait for a slot without using a lock connection.
  Waiting for a slot and acquiring the project lock share a five-second deadline. Clients should back off on `429`.
  Unrecorded sessions and workload logins do not use the shared project request budget.
- **Sign-in with OIDC:** It is off until you [connect the realm client](managed-vault-public-tls.md#connect-the-portal). It serves the command line and, behind a switch of its own, the [browser console of OpenBao](managed-vault-public-tls.md#the-browser-console). Do not point a client at the private port as a fallback.
- **MCP:** `get_vault_metadata` requires customer OAuth plus Vault read and cloud resource read. It returns recorded counts and limits for the specific project/location, not paths, values, credentials or grants.
- **Kubernetes service accounts:** A workload of a managed cluster logs in at the mount `kubernetes` with a token of the [enrolled account](managed-vault-kubernetes-eso-reference.md#enrol-an-account). The portal must reach the API of that cluster. At enrolment of a grant that reads one exact KV path, customers can download a namespaced `SecretStore` and `ExternalSecret`. The cluster operator installs [External Secrets Operator and its prerequisites](managed-vault-kubernetes-eso-reference.md#before-enrolment); the portal installs nothing.

## Export, recovery, patching and removal

**Export and retained copies.** `GET …/vault/export` streams the last verified snapshot, still sealed, as a tar bundle of `sealed.snap`, `manifest.json` and the journal. It needs an interactive operator session with service management permission and does not need the voter. The SHA-256 comes in the trailer `X-Checksum-Sha256` and as `lastExport.sha256` in the status. The [download script](../deploy/scripts/vault-export.sh) makes a new directory with `export.tar` and `receipt.json` and keeps it only if the size and the SHA-256 match. It needs `curl` and `jq`:

```sh
export OPERATOR_TOKEN VAULT   # VAULT as in the recovery kit step
deploy/scripts/vault-export.sh "$VAULT" vault-export-2026-12-31
```

Keep both files together outside the site: [a restore from this copy](#restore-from-an-exported-copy) needs both.

The console's **Export the last backup** holds the file in the browser until it is complete: use the command above for a very large one. A download that stops early, or takes nothing for a minute, ends as a broken transfer and leaves no `lastExport`: delete the file and start again. A verified transfer does not prove the copy was taken off-site. Internal backups are versioned, mutable by store administrators and may share the site's failure domain. Soft-deleting a version or removing a live credential does not erase retained copies. Treat an export as sensitive regional data; keep it away from its matching recovery kit.

**Recovery.** Follow [the regional recovery fence](managed-vault-recovery-fence.md#minimum-recovery-procedure) and [the independent recovery case procedure](vault-continuity.md#starting-a-recovery-case). Isolate all old and target workloads and freeze writes, credential issuance, billing and jobs **before** rolling back anything. Keep the old disks. Verify the exact source, seal generation and a distinct isolated target. Do not force a restore or retry an uncertain dispatch. Restored bytes do not restore authorization; unknown lineage requires owner review and old sessions must stay blocked. An operator can [restore a snapshot on a new disk](managed-vault-recovery-fence.md#restore-a-snapshot-on-a-new-disk); it asks for the challenge inside the recovery kit. The same procedure opens Vault again after its checks. A project whose access or data is not proven stays closed until a Vault administrator of that project reviews it and opens it again on the project's Vault page ([what a project finds](managed-vault-recovery-fence.md#what-a-project-finds-after-a-restore)).

**Patch and removal.** Do not upgrade a recorded Vault by replacing the image, reusing its claim or reinitializing from an empty disk. A safe one-voter patch needs a maintenance window, paused writes and issuance, a verified pre-change snapshot and independent export, checks of the original cluster and audit plus a known KV and Transit result, and an isolated rollback plan. These are required checks, not an available upgrade action. A platform upgrade can carry a new Vault chart only when that release lists the installed chart version as tested. It never restarts the voter, which takes the new chart when its pod is made again. The private edge restarts only when the new chart changes it. Until then the platform record keeps the old chart version and application login through the workload edge stays closed: the last stage of the run names the pod to delete, and the next Apply records the new version. With three voters use [the restart of the voters](#three-voters) instead. A project's Vault is removed by its administrators or with the project ([API](api.md#managed-vault-removal), [interrupted removals](vault-continuity.md#interrupted-removals)). A published platform Vault goes only [with its platform](#remove-a-platform-that-has-a-vault); an unpublished one can also be [abandoned](managed-vault-raft-claim.md#abandon-an-onboarding). Keep the provider record, seal, claims and backup store intact until then.

### Remove a platform that has a Vault

**This deletes every secret and key of every project on the platform, and the internal store with all snapshots.** What is left is the file you export and the recovery kit. A Vault that was never published needs none of these steps: start the Remove with `deleteData`.

In the console: **Take this Vault out of service**, then **Export the last backup** when the status asks for it, then **Remove managed services** at the end of the page. **Publish again** undoes the first step.

1. Take the Vault out of service with `POST …/vault/withdraw` and `{"rev": <current rev>, "confirm": "WITHDRAW VAULT <installation ID>"}`. It waits for the requests that run, and from then on no project can use its Vault. It then takes a snapshot, and answers like `vault/snapshot`. The data stays: `vault/publish` puts the Vault back into service.
2. When the snapshot is verified (`backup.lastGood` in the status is later than step 1), download it with `vault/export` and check the SHA-256. Keep the file outside the site and apart from the recovery kit. The portal knows only that the download was complete, not where the file is.
3. Start the Remove with `deleteData` set to `delete the data`. If projects have a Vault, the `409 vault_preserved` names them, and `errors.details.confirm` is the text to send as `confirm`, for example `remove lab with the Vault of 2 projects`. The console asks for the same text.

Do step 3 before the next scheduled snapshot, within six hours. After a newer snapshot, or after a project removed its own Vault, the export is no longer complete: the refusal says so, and you export again.

The run deletes the Vault first: the Argo CD application, the namespace `vault` with exactly the recorded claims, and it waits until Proxmox no longer lists their disks. A claim or volume in that namespace that the portal did not record stops it before anything is deleted. So does a platform cluster or a seed VM that does not answer: see [a lost platform](#remove-a-platform-that-is-lost). If the run stops half way, start the Remove again; it goes on from the records and asks for no new export.

At the end the seal, the settings and the status of the Vault are cleared, the provider stays as a disabled record that you can delete, and the projects are no longer attached to it. The portal keeps a record of each deleted namespace. A platform that is installed again can get a new Vault with a new recovery kit; its continuity storage needs [another scope](vault-continuity.md#after-an-abandoned-onboarding).

### Remove a platform that is lost

**Only for a platform whose seed VM and platform cluster are gone for good. Nobody can export this Vault any more: without an earlier export and its recovery kit, every secret and key is lost.** If only the Vault is damaged, [restore it](managed-vault-recovery-fence.md#restore-a-snapshot-on-a-new-disk) instead.

Start the Remove with `deleteData` and `confirm` set to `remove <installation name> and its lost platform`. In the console, tick **Go on even when the seed VM is gone or the platform cluster does not answer** and type the same text. It asks for no export, and an open recovery case does not stop it. Before it deletes anything, the run checks that the platform is really lost:

- Proxmox no longer has the seed VM. If the seed VM still exists but the cluster is beyond repair, delete the seed VM in Proxmox first.
- Nothing answers at the address of the platform cluster's API, three times in a row. If something does, the message says what to stop.

If one of the two is not true, the run ends with `vault_preserved`, nothing is deleted and the platform goes back to the state it had before. While the run checks, Vault is closed for every project. Otherwise it disables the provider and deletes the VMs that carry this installation's tag, then the Vault disks. It finds those by the claims that the portal recorded, also the disks that earlier recoveries left. Then it clears the records of the Vault and goes on as [the Remove of any lost platform](managed-services.md#remove).

The run cannot reach a Proxmox host that is offline. It does not wait for it: the VMs, disks and CDs there are listed on the finished run as `not checked`. **Delete them by hand before that host serves again**, or an old voter could start with it.

**Trust:** Namespaces share the regional service. The portal handles plaintext for authorized operations and controls the seal; operators who can administer the hosts, cluster or portal are inside this trust boundary. The normal admin interface is not a secret browser. Keep values, credential material and custody answers out of Helm values, URLs, logs and support bundles.

### Restore from an exported copy

The [recovery procedure](managed-vault-recovery-fence.md#restore-a-snapshot-on-a-new-disk) reads the snapshot from the internal store. When the store or that snapshot is lost, give the portal your exported copy instead. The portal database must still have the record of the snapshot, so export regularly: a copy whose snapshot the recovery no longer lists is refused.

1. On the host that runs the API, put `export.tar` and `receipt.json` of one export in a directory of their own. Both files must be regular files with mode `0600`, and user `10001` must own them and the directory:

   ```sh
   install -d -o 10001 -g 10001 -m 0700 /srv/vault-recovery
   install -o 10001 -g 10001 -m 0600 export.tar receipt.json /srv/vault-recovery/
   ```

2. Mount the directory read-only in the API at `/var/lib/proxcloud/vault-recovery/<installation ID>`. On Helm, with the API pinned to that host as the [continuity storage](vault-continuity.md#independent-online-anchor) requires:

   ```yaml
   api:
     extraVolumes:
       - name: vault-recovery
         hostPath: {path: /srv/vault-recovery, type: Directory}
     extraVolumeMounts:
       - name: vault-recovery
         mountPath: /var/lib/proxcloud/vault-recovery/pi-1234abcd
         readOnly: true
   ```

   With the installer, put these values under [`proxcloud.portal_values`](install.md#more-portal-settings). On Docker Compose, add the same bind mount to the service `api` in an override file of your own.
3. If the store itself was lost, make it answer again before you open the case, also when it is empty: no Apply runs while a case is open.
4. Follow the recovery procedure and choose the snapshot of the export: `tar -xOf export.tar manifest.json | jq -r .snapshot.takenAt`.
5. Remove the mount when the recovery is over, not before: the end of the recovery reads the copy again.

While the directory is there, a recovery takes the snapshot only from this copy, never from the store. Before it sends anything, the portal compares the receipt, the manifest and the snapshot with its own record, reads the whole file and checks the journal in it from the first entry. A copy that does not match is refused and the attempt is not used. The journal in the copy shows what was known at the time of the export, not what happened later: if the journal in the store is lost too, the recovery ends in `owner_review`. Snapshots and new exports always use the store.

**When the store lost the backup bucket,** the case makes the bucket and its two users again while it settles the projects, and puts the journal back from the copy. No object that is still there is replaced. Entries from after the export cannot be brought back: the journal gets an entry `lost` in the place of each, and every project stays closed until its Vault administrator has reviewed it. Ask them to compare the names on the review page with what they forgot since the export: such a path can be in the restored data again. If the bucket has only a part of the journal with a gap in it, or entries that do not belong to it, the case stays closed and writes nothing.
