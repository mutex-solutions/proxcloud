# Customer ISO media

**One Proxmox build is qualified: 9.3.1, release 9.3, build `4cbab754a7da645d`** (`GET /nodes/{node}/version` shows all three). It is qualified for the `bios` and `uefi` profiles, each with VirtIO and with SATA/e1000 devices. `windows11` is not qualified on any build. A node with another build is left out, also after an update, until a release of ProxCloud names that build.

The version endpoint names the Proxmox manager only. The portal therefore also reads the installed packages of each node and needs `qemu-server` 9.2.24 or newer, which attaches the CD raw and read-only, and `libpve-storage-perl` 9.1.26 or newer, which refuses disk images at the upload. The portal's `PVEAuditor` role on `/nodes` covers this read ([proxmox-permissions.md](proxmox-permissions.md)); there is no new permission.

URL imports, resumable browser uploads and server installation require the `server-media` offer. Enabling it requires S6 evidence that the Proxmox build opens customer media as raw, read-only CDs. Installation also needs S4 evidence for the exact build, firmware and device combination. A green general Proxmox connection test is not such proof.

## Set up the provider

1. **Make a storage for customer ISOs only.** It needs ISO content alone and a directory and backing path of its own, distinct from `local`, Kubernetes bootstrap, server seeds, backups and image imports. A directory store must be pinned to a single node; an NFS or CephFS store is shared. Check for aliases, symlinks and differently named mounts of the same backing storage: API metadata alone cannot prove physical separation. The [installer](#the-storage-with-the-installer) or [a few commands](#the-storage-by-hand) make the directory store.
2. **Give the API an ISO staging volume**: `customer_iso.staging_claim` [with the installer](#the-staging-volume-with-the-installer), `api.isoStaging` in the Helm chart, or `compose.iso-staging.yaml` [with Docker Compose](#the-staging-directory-with-docker-compose). What the volume must support is under [staging](#project-api).
3. In the admin console open **System → Cloud providers**, select the Proxmox provider and open **Storage → Customer ISO settings**. Enter the storage ID, a staging budget and the secret of the Kubernetes token `capmox@pve!capi`, choose the sources and the hardware profiles, then select **Save ISO settings**. The secret proves that this token cannot see the storage. It is encrypted and never returned; leave the field blank to keep the saved value. See [where to find the token](#find-the-kubernetes-token).
4. Select **Check ISO setup**. It reads the saved settings, writes nothing and names each [missing condition](#what-the-check-shows).
5. Turn on **New resources → Servers from customer ISOs** and confirm the licence terms: customers can install software only under their own licence, and you must separately meet the vendor's terms for hosted use. ProxCloud repeats the store and node checks and uploads, lists and deletes a small synthetic ISO. It refuses with the reason if one fails.

Saving settings or turning the offer on never makes a storage. A later change to the ISO settings or the connection turns the offer off; turn it on again to repeat its checks. Turning it off does not need a working Proxmox connection.

### The storage with the installer

Set `customer_iso.storage` in the site's `group_vars` and run `make upgrade` (or `make install`):

```yaml
proxcloud:
  customer_iso:
    storage: pc-media
    # node: pve1                         # needed when more than one node is online
    # path: /var/lib/proxcloud-media     # the default
```

Stage 10 then writes the permissions and makes an ISO-only directory store on that node. It never changes a storage that exists: it stops if one of that name differs from the settings. Without `customer_iso.storage` it makes nothing. For the largest ISO of 8 GiB keep at least 16 GiB free on the node during an import, and 24 GiB if the API's staging volume is on the same disk.

### Find the Kubernetes token

For step 3, the installer writes the CAPI token to `generated/token-capi` in the site directory. If the portal created the managed-services platform instead, use authorized access to the **seed** Kubernetes cluster: the token value is the `secret` key of Secret `pc-platform-pve` in namespace `pc-platform`. Transfer it directly to the ISO settings field; do not paste it into tickets, chat, or logs.

### The staging volume with the installer

The portal keeps each ISO on a volume of its own before the copy to Proxmox. Make the claim and its private directory on a management server, with room for your staging budget:

```sh
k3s kubectl -n proxcloud apply -f - <<'EOF'
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: iso-staging}
spec:
  accessModes: [ReadWriteOnce]
  resources: {requests: {storage: 40Gi}}
---
apiVersion: batch/v1
kind: Job
metadata: {name: iso-staging-directory}
spec:
  template:
    spec:
      restartPolicy: OnFailure
      containers:
        - name: directory
          image: busybox:1.37
          command: [sh, -ec, "mkdir -p /volume/proxcloud-iso; chown 10001:10001 /volume/proxcloud-iso; chmod 0700 /volume/proxcloud-iso"]
          volumeMounts: [{name: volume, mountPath: /volume}]
      volumes:
        - name: volume
          persistentVolumeClaim: {claimName: iso-staging}
EOF
k3s kubectl -n proxcloud wait --for=condition=complete --timeout=5m job/iso-staging-directory
k3s kubectl -n proxcloud delete job iso-staging-directory
```

Then name the claim in the site's `group_vars` and run `make upgrade`:

```yaml
proxcloud:
  customer_iso:
    staging_claim: iso-staging
```

The default storage class of k3s keeps the volume on the server where the Job ran, and the portal then runs there. With several management servers in split mode, or with `vault_continuity`, that must be the server the portal is pinned to: add `nodeSelector: {kubernetes.io/hostname: <server>}` to the Job's pod spec, beside `restartPolicy`. Do not use `nodeName`: it skips the scheduler, and the claim of that storage class stays `Pending`. That storage class does not limit the size, so watch the free space of the disk. `mgmt.ha: on` needs an RWX volume and `staging_shared: true`.

### The staging directory with Docker Compose

Make a private directory on the portal's host, on a file system with room for your staging budget:

```sh
install -d -o 10001 -g 10001 -m 0700 /srv/proxcloud-iso-staging
```

Append `:compose.iso-staging.yaml` to `COMPOSE_FILE` in `deploy/compose/.env`, add `ISO_STAGING_DIR=/srv/proxcloud-iso-staging` and run `./proxcloud-up.sh install`.

### The storage by hand

As root on one node, with your own storage ID, directory and node name. Write the permissions first:

```sh
pveum acl modify /storage/pc-media --users proxcloud@pve --roles PVEDatastoreAdmin --propagate 0
pveum acl modify /storage/pc-media --tokens 'proxcloud@pve!platform' --roles PVEDatastoreAdmin --propagate 0
# for each of capmox@pve, csi@pve and images@pve that exists on the site
pveum acl modify /storage/pc-media --users capmox@pve --roles NoAccess --propagate 0
pvesm add dir pc-media --path /var/lib/proxcloud-media --content iso --nodes pve1
```

Do not grant `PVEDatastoreAdmin` on `/storage`. The check needs the token `capmox@pve!capi` also on a site without Kubernetes. If it does not exist, create it without any permission and keep the printed secret: `pveum user add capmox@pve`, then `pveum user token add capmox@pve capi --privsep 1`. Later, the managed services setup names the command that removes such a token before it makes its own.

A separate [seed inventory token](server-seed-safety.md) must be able to list this storage too, or seed cleanup stops: leave it the `Datastore.Audit` it inherits from `/storage`. The check refuses a seed inventory token with more than audit rights here. The seed writer never uses the customer ISO storage, whether or not the offer is on.

### The settings through the API

`PUT /api/v1/admin/service/{id}` replaces `config.media` as a whole and keeps an omitted secret:

```json
{
  "config": {"media": {"storage": "pc-media", "stagingGiB": 30, "maxGiB": 8, "maxPerProject": 10, "urlMaxHours": 6, "url": true, "upload": true, "profiles": ["bios"]}},
  "secret": {"mediaCAPITokenSecret": "<secret of capmox@pve!capi>"}
}
```

`stagingGiB` has no default and must be set. The other values shown are the defaults. Then send `{"service":"server-media","offered":true,"acceptedLicence":true}` to `PUT /api/v1/admin/service/{id}/offer`.

### What the check shows

**Check ISO setup**, and **Test connection** for a provider manager, return these rows ([API](api.md)). They change nothing.

| Row | What it says |
|---|---|
| `media-store`, `media-privileges`, `media-nodes` | The storage is separate, the tokens have the right permissions, and which nodes have a qualified Proxmox build (S6). The offer needs all of them. |
| `media-install` | Which node can install a server, with which hardware. For every other node: no S6 build, no S4 hardware profile, or no storage profile for a boot disk. |
| `media-staging` | The API's staging directory, its budget, and what is free now. |
| `media-url`, `media-upload` | Whether each source would work with the offer on, or what it lacks. |
| `media-files` | Files on the storage that no import record names, for example left by an interrupted offer check (`pc-media-check-*.iso`). ProxCloud neither uses nor deletes them. Find out who owns a file before you remove it. Copies that ProxCloud knows but cannot confirm are listed [separately](#recover-an-interrupted-iso-copy). |

## Customer console

Open **ISO media** in the project and select the Proxmox provider. The library separates your project files from catalog entries. The file count spans providers; disk quota is specific to the selected provider. Import by URL requires the offer, management permission and licence confirmation. After an unconfirmed request, refresh the library before trying again. Cleanup remains available to managers when imports are closed, but catalog and in-use files cannot be deleted here.

For **Import from URL**, choose **gzip** or **bzip2** when the download is compressed. The console has separate checksum fields for the compressed download and the extracted ISO. Only enter the publisher's checksum in the field for the file it describes.

When **Upload ISO** is available, select an uncompressed ISO and confirm your licence. If the connection breaks, reload the library and select **Resume** on the staged upload, then select the same unmodified file. The portal resumes at the last saved byte, not the last byte sent. If all bytes already arrived, select **Finish** to verify and copy without sending the file again. Only the original uploader can resume; project managers can delete the session. The optional publisher checksum verifies the final file's identity.

## Project API

Select a provider attached to the project using `x-service-id` or `?serviceId=` (the header wins if both are present and valid). Without either the normal project compute-provider selection applies. Project tokens require `read` for listing and `manage` for creating or deleting, in addition to the caller's project permissions.

| Method and path | Result |
|---|---|
| `GET /api/v1/project/{id}/media` | `200` with `data` listing the project's rows, including failed and checking rows. A ready catalog entry is included only when the offer is open, its source matches an approved release, and an operator has acknowledged the licence of that exact artifact. Catalog claims and licence records are not returned. |
| `GET /api/v1/project/{id}/media/capabilities` | `200` with `serviceId`, `importEnabled`, `installEnabled`, `installHardware`, `uploadEnabled`, `uploadChunkBytes`, `canManage`, `maxGiB`, `maxPerProject`, `urlMaxHours` and `projectCount` in `data`. The count includes all project-owned rows across providers, not catalog entries. `canManage` is independent of the offer. `installEnabled` requires an eligible manager and at least one qualified hardware combination on a node with bootable storage. The create job rechecks the selected files and placement. |
| `POST /api/v1/project/{id}/media` | For URL import: `{"name":"Installer","url":"https://example.org/installer.iso","acceptedLicence":true}`. For a compressed URL, add `"compression":"gzip"` or `"compression":"bzip2"` and optionally `packedSha256` of the compressed download. Waits for staging and the copy: `201` ready, `202` checking, or `422` failed when the copy finished with no file. The import continues when the client disconnects or a gateway times out first (`504`); then follow the row in the library, and do not send the request again. For browser upload: send positive integer `sizeBytes` **instead of** `url`; `201` returns an `uploading` row without reading ISO bytes. Either source accepts an optional hex `sha256` of the uncompressed file. These responses return the row in `data`. |
| `HEAD /api/v1/project/{id}/media/{mediaId}/content` | `204`, with `Upload-Offset` set to the last committed offset. Only the session creator, while still a project manager, can use the upload content/complete routes. |
| `PUT /api/v1/project/{id}/media/{mediaId}/content?offset=N` | Stream one nonempty binary chunk with an exact `Content-Length`, at most 32 MiB and no more than the bytes remaining. `204` with the new `Upload-Offset`. An offset mismatch returns `409`; use HEAD before retrying. An oversized chunk is refused with `413`; on `429`, wait for `Retry-After`. Each chunk read has a five-minute deadline. |
| `POST /api/v1/project/{id}/media/{mediaId}/complete` | No body. Requires the entire file, checks the same headers and digest as URL imports, then performs the same journaled Proxmox copy. Returns the row as `201` ready, `202` checking or `422` failed. After a lost completion reply, check the library first; never start another upload to replace a checking row. |
| `DELETE /api/v1/project/{id}/media/{mediaId}` | `204`, no body. Managers can cancel a staged browser upload, but not interrupt an active operation. `409` if claimed (also by an attach that was not confirmed: [eject](#install-a-server) it), busy, referenced in visible VM configs or not verifiably settled. A locked or unreadable server of another project does not hold it back; one of the same project does, unless the lock is of a backup or a snapshot. Once removal has begun, the API tries it again every ten minutes. Closing the offer does not close cleanup. |

The audit log names who did what to an ISO, with the resource type `MEDIA`: `CREATE` for an import and for a new upload, `COMPLETE_UPLOAD` and `DELETE`. An import or a completion that answers `422` is an event with the outcome `FAILURE`. A refused request and the single chunks of an upload write no event, and no event holds the source URL.

Set `PROXCLOUD_UPLOAD_DIR` on the API to an absolute, private, operator-owned staging directory (mode `0700`), and set a positive `config.media.stagingGiB`. The API fetches HTTP(S) itself, checking redirect targets and dial addresses. It reserves staging and project disk quota before reading the body. It reserves the stated length for a raw URL with a known length and the full per-ISO limit for compressed or unknown-length URLs. A stall of one minute or the configured total deadline aborts the fetch. For a compressed URL, both the download and the expanded ISO must fit the existing per-ISO size limit. The API hashes the download while unpacking into a single staging file, then checks the complete stream and both supplied digests before starting a copy to Proxmox. A successful copy uses the measured raw size and SHA-256. Formats other than gzip and bzip2, including ZIP, xz and nested compression, are not unpacked. Direct browser uploads remain raw only.

The API checks the raw ISO/UDF descriptor and refuses disk-image headers. It does not store the source URL, mount the file or execute it. These checks are not a substitute for S6. Staging holds are returned only after the private file is removed. A failed import still reserves project disk quota for any remaining staging hold, unsettled copy or provider file. Overlapping holds for one ISO count once, at the largest reserved size. This is a quota check, not a charge.

The staging filesystem must support hard links, `flock`, stable inode numbers and file/directory sync. For browser uploads, also set `PROXCLOUD_UPLOAD_RESUMABLE=true` only when every API replica sees the same durable private directory. In Helm set `api.isoStaging.existingClaim` to an existing PVC, pre-create its `api.isoStaging.subPath` (default `proxcloud-iso`) with mode `0700` owned by API UID 10001, and use a shared RWX volume with `api.isoStaging.shared=true` for more than one replica. With `shared=false` an upgrade stops the old API pod before it starts the new one, because the volume may attach to one node only, and the API is away for some seconds. The installer and the Compose file set both variables for you. The API refuses a staging directory whose mode is not exactly `0700` or a staged file that is not `0600`. The chart therefore sets no `fsGroup` on the API pod when this PVC is configured, also with the native Vault listener (`api.vaultNative`). If another setting or an earlier pod had a volume driver change the modes, set them back on the volume. The chart cannot verify the actual volume's locking or semantics. Size the ingress to allow up to 32 MiB and five minutes per request (the chart does it for ingress-nginx, the installer and the Compose file for Traefik) and allow enough time for the completion request; the API still enforces the cap and journals the push independently of the connection. A different mount will not release holds for the original filesystem; do not copy or reset its hidden volume identity marker to work around that fence.

Browser upload uses the portal's login session, not API keys or project tokens. Only one browser upload may be in progress per project across providers. In a project that may [install physical servers from its own ISO](metal-iso.md), a finished upload keeps its staging copy and its share of `stagingGiB` until 24 hours after the last append. A session reserves the whole declared size before its first byte and expires after 24 hours without a successful append. Expiry retries local cleanup and releases the hold only on the original volume. An unsettled Proxmox task does not expire.

## Recover an interrupted ISO copy

The API records each copy before sending its multipart POST to Proxmox. An uncertain copy keeps its disk quota and blocks other media, image, migration-file and template uploads on that provider. While a copy runs or is uncertain, a new URL or catalog import on that provider answers `409` before it downloads anything.

One upload runs at a time on a provider. A URL or catalog import whose download has ended keeps its staged file and waits up to 61 minutes for its turn; the row stays `uploading`. Only after that, or when the API stops, it becomes `failed`. After a lost response, list the rows instead of resubmitting the URL.

The API checks a bounded batch of interrupted operations at startup and every ten minutes, even when the offer is closed. The first pass starts after the API sets up Metal lease checks. A stopped copy with an exact file becomes `ready`; confirmed absence becomes `failed`. Only an existing `deleting` row resumes removal. Recovery never repeats an upload or clears a copy by age.

When a guest holds back a removal, the API log names it on each pass (`an ISO is not removed yet because of a guest`, with the VM number, node and reason). A project in deletion shows the same reason in the operator console. A project's ISO waits for guests of that project, and for guests outside the projects' pools whose configuration cannot be read. A catalog ISO waits for any locked or unreadable guest. The lock of a backup or a snapshot holds back neither, as it leaves the configuration as it is. Clear a lock that a dead task left with `qm unlock <vmid>`, after you have checked that no task is at work on the VM. Bring a node that is down back, or remove it from the cluster if it is lost. The customer sees only that the ISO is not settled yet.

An interrupted URL download is not resumable. Cleanup uses the original volume marker, the row's private filename and its locked inode. If the API never dispatched a copy, cleanup marks the row `failed` and releases its byte reservations. Remove the failed row to free its file-count slot. If a copy may have started, only the local staging hold is released. Restore the original mount if unavailable. Older reservations without a recorded volume and inode require manual investigation.

In the admin console, open the provider's **Storage** tab. **Unconfirmed ISO copies** shows the pending copies and removals, and lets an operator with `admin:service:manage` settle a copy without a task ID after the inspection in step 2. The card is hidden while there are none. The same through the API, signed in:

1. `GET /api/v1/admin/service/{id}/media-attempts` lists checking and deleting attempts for that provider. Match the cluster fingerprint, storage backing, destination node, exact filename, start time, size and SHA-256. `taskNodes` lists possible API-entry nodes separately from the destination. An empty `taskDigest` means the reply did not identify a task.
2. Inspect the original site, including every possible API-entry node. Confirm that no upload is still spooling, queued or writing. If the file exists, verify its ownership and SHA-256 on the store. Do not resolve an uncertain or partial file.
3. For a `checking` row, `POST /api/v1/admin/service/{id}/media-attempts/{mediaId}/resolve` with `projectId` (empty for the site catalog), `attempt`, `clusterKey` and `backing` copied from the diagnostic and `outcome` set to `absent` or `present`. The API rechecks the task and inventory, records the operator decision in the audit log, and returns the new state. `present` keeps the file and its quota; neither outcome deletes a file.

If the original storage will not come back, choose **The copy is gone**, or send `outcome` `gone` to the same route. This removes the row and records the decision (`state` is `deleted`) without deleting a file. For a `deleting` row, it ends the charge and releases quota; it returns `409` while the original storage still shows the file.

For a `checking` row, it releases the copy's quota and upload hold only after the original cluster shows that the storage definition was removed or replaced and no upload task can still write the copy. If the node hosting a local store is permanently lost, remove that node from the Proxmox cluster and delete the old storage definition before choosing **The copy is gone**. The portal verifies the original cluster through a surviving node. Keep the portal's `Datastore.Audit` permission on the storage path so it can confirm removal. Any local staging hold or physical server using the staged file must clear first. If the node or store is only offline, restore it instead and let normal recovery settle the copy or removal.

A write-off requires complete cluster membership visibility (`Sys.Audit` on `/` and every current cluster node). If the task ID is lost, the portal checks uploads on all current nodes. If the task is known and its node is still a member, the portal must verify that it stopped. Only confirmed removal from the cluster lets the portal skip a node's tasks. A running or unverifiable task, unreachable or changed cluster, incomplete listing or contradictory result returns `409` and retains the hold. Restore access and inspect again.

## Storage charges

A project ISO starts billing when Proxmox confirms the copy. The `media` meter rounds each file's uncompressed size up to whole GiB. A file of 1 GiB plus one byte counts as 2 GiB. Staging space, unconfirmed copies and catalog media are free. Ejecting a disc or deleting its server does not stop storage charges. Delete the file from the library; billing ends when the provider confirms the file is gone, including the last partial hour.

New default plans price `media` at the project image rate (`0.000068` USD per GiB-hour). Setup flags an enabled ISO offer without a public media price. A rule added later can charge earlier storage in the open billing cycle.

For an existing plan, open **System → Price plans** and add or edit one hourly `media` rule on `size_gb` at your image rate. Name it exactly `Project ISO storage`. Do not create a second public plan or rerun `seed-operator.py` to add the rule. The script matches rules by name: it overwrites rates for matching names and can add a second charge if your rule has a different name.

## Operator site catalog

The site can import the approved **OPNsense 26.7 DVD for amd64**. The API downloads it over HTTPS from the upstream release directory and checks the packed SHA-256, the unpacked ISO's SHA-256, and the detached signature against the release key published in the [OPNsense release announcement](https://github.com/opnsense/changelog/blob/master/community/26.7/26.7). No bytes reach Proxmox unless all checks pass. The site, not ProxCloud, obtains and stores the installer. The ISO and its notices are unchanged; this is not a preinstalled appliance or an endorsement by the publisher. Update the installed system to the current supported patch release before putting it into service.

Enable the provider's server-media offer and URL imports, configure private ISO staging and a dedicated ISO store, and qualify a Proxmox node as for project URL imports. Catalog imports use that same staging budget and provider capacity, but no project's ISO quota. Review the licence for the exact artifact, including bundled software notices. Acknowledgement is separate from import; it records that the operator read the licence, not that the rights holder granted permission.

In the admin console, open **System → Cloud providers**, select the Proxmox provider and open **Storage → Official ISO catalog**:

1. Choose a reviewed release and select **Add the official ISO**. The list shows **Downloading** or **Checking** while the site works. The import continues if you leave the page.
2. A finished import shows **Ready · Hidden from customers**. Follow the licence link, select **I have read the licence of this file**, then **Acknowledge licence**.
3. The entry shows **Ready · Visible to customers** when the provider's server-media offer is on. While the offer is off it stays hidden.

**Remove** appears only for an import that the portal made itself and no server uses. Removing hides the ISO from new servers at once. If Proxmox cannot confirm the deletion, the entry stays at **Removing** and the API retries every ten minutes; you can also select **Remove** again.

The same steps through the API:

| Method and path | Permission and result |
|---|---|
| `GET /api/v1/admin/service/{id}/media-catalog/releases` | `admin:service:read`. Lists approved release IDs, display names, licence revisions and links to the publisher's licence. |
| `POST /api/v1/admin/service/{id}/media-catalog` | Signed-in operator with `admin:service:manage`; send `{"releaseId":"opnsense-26.7-dvd-amd64"}`. No URL, checksum or signature assertion is accepted. Returns `201` for a new ready row or `202` while a copy is being checked. Repeating the same release ID on that provider returns the original row (`200`), never another upload, even if the first response was lost. |
| `GET /api/v1/admin/service/{id}/media-catalog` | `admin:service:read`. Lists site-owned rows, including hidden ones, with the operation state, `inUse`, and `removalEligible`. Eligibility is based on the recorded copy identity and is not proof that a live deletion is safe. No project or server claims, source URL, or storage/task identifiers are returned. |
| `PUT /api/v1/admin/service/{id}/media-catalog/{mediaId}/licence` | Signed-in operator with `admin:service:manage`; send `{"acceptedLicence":true}`. Only a ready row with exact approved provenance can be acknowledged. Customers can choose it on that provider only after acknowledgement and while the offer is enabled. |
| `DELETE /api/v1/admin/service/{id}/media-catalog/{mediaId}` | Signed-in operator with `admin:service:manage`. `204` after removing an unused import, so the release can be imported again. For a ready import, the API first checks that the cluster, storage backing, file name, size and creation time match its own import record, and that no project claims the ISO and no current or pending VM config refers to it. It then deletes that one file and the row. For a failed import it removes only the row, after staging is released and any settled copy is confirmed absent. `409` if the ISO is in use, a check fails, or the row has no import record. |

A Proxmox provider cannot be deleted while any ISO row is left on it, failed and catalog rows included (`400`), because only that provider can settle a copy and remove its file. Resolve unfinished copies, then remove the projects' files and the catalog entries first.

Legacy catalog rows stay hidden and cannot acquire new claims. The portal does not automatically eject them. An exact, already-mounted and claimed disc can remain attached during normal boot or recovery if the provider, node and storage checks still pass. A legacy row or a digest match alone is not proof that the portal owns the storage object. Such rows cannot be removed in the portal; check the file on the store yourself.

## Install a server

From **Compute → ISO media**, check that the file is ready on the selected provider. Choose **From an ISO** in server creation, select the installation disc and optional drivers disc, then set the size of the blank boot disk. Use the guest console to complete installation. The reserved network addresses are shown for manual configuration; the portal does not create a guest login.

Once the provider offers both compute and installation media, use `POST /api/v1/project/{id}/cloud` with the normal server permissions and a project network. Replace `imageId` with `source`. Supply row IDs from this provider's media list, never Proxmox volume names. The optional `driversMediaId` must differ from `mediaId`.

```json
{
  "type": "SERVER",
  "data": {
    "name": "installer-1",
    "flavorId": "small",
    "networkIds": ["project-network-id"],
    "source": {"type": "media", "mediaId": "0123456789abcdef01234567"},
    "hardware": {"profile": "bios", "compatible": false},
    "rootVolume": {"sizeGiB": 32, "type": "standard"}
  }
}
```

Choose a bootable storage profile, or omit `rootVolume.type` to use the flavor or provider default. The disk must be at least the flavor size. Normal quota, storage capacity, firewall, security group, address and placement checks apply. `import`, `imageId`, login credentials, SSH keys, user data and metadata are mutually exclusive with this source. No seed or cloud-init drive is written, including when the operator has configured vendor data.

`202` returns a `BUILD` server row. The durable job claims both files before attaching them, checks the exact cluster, storage backing, file inventory and qualified node, then configures the firewall before first start. If the rename or read-back is uncertain, the job looks for the same VM by UUID rather than replacing its disk. When cleanup confirms that an unfinished VM was destroyed, it releases only the discs claimed by that build. If that release fails, the next sync repeats it once no guest refers to the ISO. A failed job alone does not release them. Do not repeat a create after losing the response.

Install through the graphical console. On either the console or server page, find **Set these in the guest**. Match the adapter by MAC address and select DHCP where shown. For a static adapter, enter the reserved address and prefix, and any gateway, DNS servers and MTU shown. Leave the gateway blank if none is configured. If you attach or detach a public IP, apply the updated settings in the guest; rebooting does not apply them automatically. The panel remains available after you enable the guest agent. An address stays **Reserved** on its configured adapter until the agent reports that address on the same MAC, even if another adapter reports it.

The installer boots first until you **stop the server and eject the media**, then start the server again. No automatic disk-first boot or hot eject is assumed. **Eject ISO** appears when a disc is attached or the server still holds a disc from an unconfirmed attach, even with the offer closed. The server row reports `data.server.source` (`type`, `profile`, `compatible`, `attached`), `mediaAttached`, and `capabilities` for `ejectMedia`, `resetPassword`, `rebuild`, `protect`, `migrate` and `createImage`, each with `available` and an optional `reason`. A capability describes the media restriction only; normal server checks still apply. See [the API reference](api.md#iso-server-networking) for the network fields.

A server installed from an ISO can also be the router and firewall of a network, where the operator allows it: see [Networks with your own gateway server](api.md#networks-with-your-own-gateway-server).

Send `{"action":"EJECT_MEDIA","data":{}}` or another action below to `POST /api/v1/project/{id}/cloud/{resourceId}/action`. The server must be stopped and free of conflicting tasks. Success returns `200` with the refreshed server in `data.result`. Invalid arguments return `400`; an incompatible state or unverified operation can return `409`. The offer remains off by default; an unavailable provider or missing coordination service can return `503`.

| Action | `data` | Effect |
|---|---|---|
| `ATTACH_MEDIA` | `{"mediaId":"0123456789abcdef01234567","slot":"sata4"}` | Attach to an empty installer (`sata4`) or driver (`sata5`) slot, also for rescue on a normal server. A failed precheck, or a write that Proxmox refused, does not reserve the new disc. An unconfirmed write keeps it reserved until `EJECT_MEDIA`. |
| `BOOT_FROM_MEDIA` | `{}` | Put `sata4` before the actual boot disk. Does not start the server. |
| `EJECT_MEDIA` | `{}` | Remove both customer CDs and boot from disk. Available with the offer closed if the store identity is unchanged. Also frees an ISO that an unconfirmed attach left reserved: the server must be stopped, without an active task, and its current and pending configuration without the disc. |
| `SET_GUEST_AGENT` | `{"installed":true}` | Enable or disable the agent device on an ISO-installed server. Install the software in the guest separately. Password reset requires the agent to answer. |

In the console, stop the server and use **Installation media** on its page: **Attach ISO** offers the ready ISOs of the server's own provider as boot disc or drivers disc, **Boot from ISO** makes the next start use the boot disc, and **Eject ISO** returns to the disk. If an attach could not be confirmed, **Eject ISO** also frees the ISO that it left reserved. ISO-installed servers also have the **Guest agent installed** switch. Attach and boot need an available installation offer and management permission; eject stays available without them. A refused change shows the reason and is not repeated automatically; reload the page to see the current state before trying again.

Template rebuild is unavailable on ISO-installed servers. While media is attached, template rebuild and image capture are refused. Snapshots and backups retain their normal storage restrictions. On rollback or restore, the server stays stopped until customer CDs have been checked and reclaimed or dead references removed. The cleaner never removes the seed drive. Eject releases claims only after verifying the configuration; deleting a server releases claims but does not delete the media files. If that release was interrupted, or the server was removed in Proxmox, a later sync or the deletion of the project releases them, once the server's row is archived. An ISO of the project that no other server holds is released only when no guest refers to it. Each ISO is released on its own: one that other servers still use, such as an ISO of the catalog, does not hold back the others.

### Going back to 0.19

Before stopping the 0.20 API, stop each server with a customer ISO attached and choose **Installation media → Eject ISO**. This also ends rescue and works with the offer closed. Attaching a disc alone does not change the boot order, but an ISO install or **Boot from ISO** puts the disc first until you eject it. Restoring the portal database does not change that order, and 0.19 has no eject action.

If a server still boots the ISO after you go back, **do not use Rebuild**: it replaces the disk. Stop the VM and inspect `qm config <vmid>` in Proxmox. Verify the VM, identify its boot disk (the disk after `sata4` in `boot`) and check the volume names and `media=cdrom` on `sata4` and `sata5`. Remove only slots that contain this server's customer ISOs. For example, **only if the boot disk is `scsi0` and the only customer ISO is on `sata4`**, run `qm set <vmid> --boot order=scsi0 --delete sata4`. Include `sata5` in the comma-separated list only for a verified driver ISO. Never remove a data disk or seed drive. If the devices are unclear, stop and verify them before making any change. Check `qm config <vmid>` again before starting the VM.

### Moves and protection with an ISO attached

An ISO on a node-local store keeps its server on that node: eject it before you move or protect the server. An ISO on a shared store (NFS or CephFS) can stay attached. Right before the change, the API reads the exact file from each host concerned and checks that the host is online and qualified for the server's hardware:

- **Move:** the target host.
- **Protection on local ZFS:** the server's host and the replica's host. A host that is not qualified is not chosen for the replica.
- **Protection on shared storage:** every host of the cluster, since Proxmox can restart the server on any of them.

`ATTACH_MEDIA`, `BOOT_FROM_MEDIA` and a start of a protected server ask the same hosts again and answer `409` when one of them does not pass, for example while a host is down. Eject the ISO, or remove the protection first. A rollback or a restore of a protected server that would bring back such an ISO empties the slot instead. Proxmox restarts a protected server without asking the portal: after a Proxmox upgrade of a host, check that its new build is qualified before you leave ISOs attached to protected servers.

### CPU type

A server installed from an ISO has the CPU of the node it runs on (Proxmox CPU type `host`), as a server made from an image has. There is no setting for it. What a system needs is therefore a question for the node:

| System | Needs |
|---|---|
| Debian 13, Ubuntu 26.04, OPNsense 26.7 | any x86-64 node |
| Enterprise Linux 9 (AlmaLinux, Rocky Linux and others) | `x86-64-v2` |
| Enterprise Linux 10 | `x86-64-v3`: a node CPU with AVX2 |

On an older CPU the installer stops with a kernel panic soon after its boot menu ("Attempted to kill init"). Choose an older release of the system, or ask the operator for a newer node.

### Hardware profiles and quota

Use one exact `{profile, compatible}` pair returned in `installHardware` for the selected provider. Never combine a profile from one entry with the device selection from another. A missing or empty list means no installation is available. The API and wizard recheck the selection; the list does not reserve a host or guarantee that the selected media is present on it.

| Profile | Firmware and devices | Extra project disk quota |
|---|---|---|
| `bios` | SeaBIOS, no firmware disk | None |
| `uefi` | OVMF, 4 MiB EFI variables disk without pre-enrolled keys | 1 GiB |
| `windows11` | OVMF with pre-enrolled keys and a separate TPM 2.0 state disk. Minimum 2 vCPUs, 4096 MiB RAM and a 64 GiB boot disk. | 2 GiB |

`compatible: true` selects SATA (`sata0`) and e1000. `false` selects VirtIO SCSI (`scsi0`) and VirtIO networking. The default is `false` except for `windows11`, which defaults to SATA. For Windows 11 with VirtIO SCSI, supply a distinct ready `driversMediaId`; load the storage driver from the second CD during setup. The portal neither supplies drivers nor grants Windows licences. The profile switch does not restrict which software you may install using a generic profile.

Operators can narrow the qualified set with `config.media.profiles` (default `["bios"]`). Windows 11 requires both `"windows11"` in this list and the separate `config.media.windows11: true` opt-in. Neither setting qualifies a build. The S6 list has one build and the S4 list has its four `bios` and `uefi` pairs, see the top of this page; no `windows11` pair is qualified yet. The installer remains CD-first with stopped eject until S3 and S8 are verified.

EFI and TPM each consume one rounded GiB of quota, separate from the requested root size. They are VM state, not detachable volumes or separate billing items. They remain after eject and are deleted with the VM. After eject such a server can be moved and protected like any other. The API first verifies that the EFI and TPM disks are the ones it was installed with. For protection they must be on the same kind of storage as its other disks (all local ZFS or all shared), and the replica's host needs room for them. Image capture remains unavailable on these profiles. Recovery checks the firmware profile and required disks before replacing the VM configuration; unverified state prevents restart or cleanup and requires operator investigation.
