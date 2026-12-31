# Customer ISO media

**No Proxmox build or installation profile is qualified yet.** URL imports, resumable browser uploads and server installation require the `server-media` offer. Enabling it requires S6 evidence that the Proxmox build opens customer media as raw, read-only CDs. Installation also needs S4 evidence for the exact build, firmware and device combination. A green general Proxmox connection test is not such proof.

Configure a Proxmox provider's `config.media.storage` with a dedicated ISO-only storage ID, directory and backing path, distinct from `local`, Kubernetes bootstrap, server seeds, backups and image imports. A node-local directory store must be pinned to a single node; an NFS or CephFS store is shared. Check for aliases, symlinks and differently named mounts of the same backing storage at setup: API metadata alone cannot prove physical separation. Settings reserved for the media workflow are `stagingGiB`, `maxGiB` (default 8), `maxPerProject` (10), `urlMaxHours` (6), `url` and `upload` (both default true when the source is implemented).

Grant the existing `PVEDatastoreAdmin` role on `/storage/<media ID>` only, without propagation, to the portal user and its privilege-separated token as applicable. Do not grant the role on `/storage`. The Kubernetes token and any configured seed inventory token must not have privileges on the media store. An operator can supply the existing `capmox@pve!capi` credential as `secret.mediaCAPITokenSecret` on the provider for the fence check; the secret is encrypted and is not returned by the admin API. The seed writer skips the configured customer ISO storage regardless of the offer's state.

Run **Test connection** as a provider manager after saving the settings. Its `media-*` rows are read-only diagnostics. Unqualified and unreachable nodes are named individually. The administrative `PUT /api/v1/admin/service/{id}/offer` with `{"service":"server-media","offered":true,"acceptedLicence":true}` requires fresh checks against the saved provider plus successful upload, inventory read-back and deletion of a small synthetic ISO. Customers can install software only under their own licence; the operator must separately meet the vendor's terms for hosted use. Changes to relevant provider settings close the offer. Closing does not require a working Proxmox connection.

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
| `POST /api/v1/project/{id}/media` | For URL import: `{"name":"Installer","url":"https://example.org/installer.iso","acceptedLicence":true}`. For a compressed URL, add `"compression":"gzip"` or `"compression":"bzip2"` and optionally `packedSha256` of the compressed download. Waits for staging and the copy: `201` ready, `202` checking, or `422` failed when the copy finished with no file. For browser upload: send positive integer `sizeBytes` **instead of** `url`; `201` returns an `uploading` row without reading ISO bytes. Either source accepts an optional hex `sha256` of the uncompressed file. These responses return the row in `data`. |
| `HEAD /api/v1/project/{id}/media/{mediaId}/content` | `204`, with `Upload-Offset` set to the last committed offset. Only the session creator, while still a project manager, can use the upload content/complete routes. |
| `PUT /api/v1/project/{id}/media/{mediaId}/content?offset=N` | Stream one nonempty binary chunk with an exact `Content-Length`, at most 32 MiB and no more than the bytes remaining. `204` with the new `Upload-Offset`. An offset mismatch returns `409`; use HEAD before retrying. An oversized chunk is refused with `413`; on `429`, wait for `Retry-After`. Each chunk read has a five-minute deadline. |
| `POST /api/v1/project/{id}/media/{mediaId}/complete` | No body. Requires the entire file, checks the same headers and digest as URL imports, then performs the same journaled Proxmox copy. Returns the row as `201` ready, `202` checking or `422` failed. After a lost completion reply, check the library first; never start another upload to replace a checking row. |
| `DELETE /api/v1/project/{id}/media/{mediaId}` | `204`, no body. Managers can cancel a staged browser upload, but not interrupt an active operation. `409` if claimed, busy, referenced in visible VM configs or not verifiably settled. Closing the offer does not close cleanup. |

Set `PROXCLOUD_UPLOAD_DIR` on the API to an absolute, private, operator-owned staging directory (mode `0700`), and set a positive `config.media.stagingGiB`. The API fetches HTTP(S) itself, checking redirect targets and dial addresses. It reserves staging and project disk quota before reading the body. It reserves the stated length for a raw URL with a known length and the full per-ISO limit for compressed or unknown-length URLs. A stall of one minute or the configured total deadline aborts the fetch. For a compressed URL, both the download and the expanded ISO must fit the existing per-ISO size limit. The API hashes the download while unpacking into a single staging file, then checks the complete stream and both supplied digests before starting a copy to Proxmox. A successful copy uses the measured raw size and SHA-256. Formats other than gzip and bzip2, including ZIP, xz and nested compression, are not unpacked. Direct browser uploads remain raw only.

The API checks the raw ISO/UDF descriptor and refuses disk-image headers. It does not store the source URL, mount the file or execute it. These checks are not a substitute for S6. Staging holds are returned only after the private file is removed.

For browser uploads, also set `PROXCLOUD_UPLOAD_RESUMABLE=true` only when every API replica sees the same durable private directory and its filesystem supports hard links, `flock`, and file/directory sync. In Helm set `api.isoStaging.existingClaim` to an existing PVC, pre-create its `api.isoStaging.subPath` (default `proxcloud-iso`) with mode `0700` owned by API UID 10001, and use a shared RWX volume with `api.isoStaging.shared=true` for more than one replica. The chart cannot verify the actual volume's locking or semantics. Size the ingress to allow up to 32 MiB per request and allow enough time for the completion request; the API still enforces the cap and journals the push independently of the connection. A different mount will not release holds for the original filesystem; do not copy or reset its hidden volume identity marker to work around that fence.

Browser upload uses the portal's login session, not API keys or project tokens. Only one browser upload may hold staging per project across providers. A session reserves the whole declared size before its first byte and expires after 24 hours without a successful append. Expiry retries local cleanup and releases the hold only on the original volume. An unsettled Proxmox task does not expire.

The copy attempt is recorded before its multipart POST to PVE. An uncertain copy retains its disk quota and blocks other media, image, migration-file and template uploads on that provider. Do not resubmit a URL after a lost reply; list the rows first. DELETE can settle a known stopped task using its exact storage listing. An attempt with no task ID, a changed store/cluster, or an orphaned staging hold after an API crash needs operator investigation; there is no time-based unlock or automatic second POST. There is no operator reconciliation command or billing meter in this increment.

## Operator site catalog

The catalog has no approved releases yet. This increment does not download or register an official ISO and does not offer a catalog import button or an arbitrary-URL substitute. The existing project URL importer does not create catalog rows. A future official import needs the reviewed mirror, published packed digest, licence revision, and signature verification where upstream supplies a signature. M5 can stage and check the packed digest, but it does not establish official provenance or verify a publisher signature. Do not populate the catalog by relabelling a project upload.

Use the provider's ID in the operator API below. These routes never change a provider offer and do not list or modify project-owned ISOs.

| Method and path | Permission and result |
|---|---|
| `GET /api/v1/admin/service/{id}/media-catalog` | `admin:service:read`. Lists site-owned rows, including hidden ones, with a boolean `inUse`. Does not return which servers or projects hold claims, storage/task identifiers, or the source URL. |
| `PUT /api/v1/admin/service/{id}/media-catalog/{mediaId}/licence` | Signed-in operator with `admin:service:manage`; send `{"acceptedLicence":true}` after reading the licence for that artifact. Records the operator and time. A row without approved provenance returns `409`; the acknowledgement is not permission from the rights holder. |
| `DELETE /api/v1/admin/service/{id}/media-catalog/{mediaId}` | `admin:service:manage`. Explicitly remove an unclaimed site-owned row only after the existing storage and VM reference checks. Works with the offer closed. `409` for an active claim, unresolved attachment, or unverified storage operation. A project-owned row or row from another site is not found here. |

Legacy catalog rows are hidden and cannot acquire new claims. The portal does not automatically eject them. An exact, already-mounted and claimed disc can remain attached during normal boot or recovery if the existing provider, node and storage checks still pass. An unverified reference requires manual review. Use explicit stopped eject before deleting a claimed catalog ISO.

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

`202` returns a `BUILD` server row. The durable job claims both files before attaching them, checks the exact cluster, storage backing, file inventory and qualified node, then configures the firewall before first start. If the rename or read-back is uncertain, the job looks for the same VM by UUID rather than replacing its disk. Unresolved claims may require operator investigation. Do not repeat a create after losing the response.

Install through the graphical console. Use DHCP where provided; otherwise enter the reserved addresses in the guest. The installer boots first until you **stop the server and eject the media**, then start the server again. No automatic disk-first boot or hot eject is assumed. The server row reports `data.server.source` (`type`, `profile`, `compatible`, `attached`), `mediaAttached`, `addressMode: "reserved"` without an agent and `capabilities` for `ejectMedia`, `resetPassword`, `rebuild`, `protect`, `migrate` and `createImage`, each with `available` and an optional `reason`. A capability describes the media restriction only; normal server checks still apply.

Send `{"action":"EJECT_MEDIA","data":{}}` or another action below to `POST /api/v1/project/{id}/cloud/{resourceId}/action`. The server must be stopped and free of conflicting tasks. Success returns `200` with the refreshed server in `data.result`. Invalid arguments return `400`; an incompatible state or unverified operation can return `409`. The offer remains off by default; an unavailable provider or missing coordination service can return `503`.

| Action | `data` | Effect |
|---|---|---|
| `ATTACH_MEDIA` | `{"mediaId":"0123456789abcdef01234567","slot":"sata4"}` | Attach to an empty installer (`sata4`) or driver (`sata5`) slot, also for rescue on a normal server. |
| `BOOT_FROM_MEDIA` | `{}` | Put `sata4` before the actual boot disk. Does not start the server. |
| `EJECT_MEDIA` | `{}` | Remove both customer CDs and boot from disk. Available with the offer closed if the store identity is unchanged. |
| `SET_GUEST_AGENT` | `{"installed":true}` | Enable or disable the agent device on an ISO-installed server. Install the software in the guest separately. Password reset requires the agent to answer. |

Template rebuild is unavailable on ISO-installed servers. While media is attached, migration, protection, template rebuild and image capture are refused, including for shared stores until relocation has been qualified. Snapshots and backups retain their normal storage restrictions. On rollback or restore, the server stays stopped until customer CDs have been checked and reclaimed or dead references removed. The cleaner never removes the seed drive. Eject releases claims only after verifying the configuration; deleting a server releases claims but does not delete the media files.

### Hardware profiles and quota

Use one exact `{profile, compatible}` pair returned in `installHardware` for the selected provider. Never combine a profile from one entry with the device selection from another. A missing or empty list means no installation is available. The API and wizard recheck the selection; the list does not reserve a host or guarantee that the selected media is present on it.

| Profile | Firmware and devices | Extra project disk quota |
|---|---|---|
| `bios` | SeaBIOS, no firmware disk | None |
| `uefi` | OVMF, 4 MiB EFI variables disk without pre-enrolled keys | 1 GiB |
| `windows11` | OVMF with pre-enrolled keys and a separate TPM 2.0 state disk. Minimum 2 vCPUs, 4096 MiB RAM and a 64 GiB boot disk. | 2 GiB |

`compatible: true` selects SATA (`sata0`) and e1000. `false` selects VirtIO SCSI (`scsi0`) and VirtIO networking. The default is `false` except for `windows11`, which defaults to SATA. For Windows 11 with VirtIO SCSI, supply a distinct ready `driversMediaId`; load the storage driver from the second CD during setup. The portal neither supplies drivers nor grants Windows licences. The profile switch does not restrict which software you may install using a generic profile.

Operators can narrow the qualified set with `config.media.profiles` (default `["bios"]`). Windows 11 requires both `"windows11"` in this list and the separate `config.media.windows11: true` opt-in. Neither setting qualifies a build. The physical S4 and S6 lists are both empty. The installer remains CD-first with stopped eject until S3 and S8 are verified.

EFI and TPM each consume one rounded GiB of quota, separate from the requested root size. They are VM state, not detachable volumes or separate billing items. They remain after eject and are deleted with the VM. Migration, protection and image capture remain unavailable on these profiles even after eject. Recovery checks the firmware profile and required disks before replacing the VM configuration; unverified state prevents restart or cleanup and requires operator investigation.
