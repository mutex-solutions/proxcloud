### Fixed

- **Proxmox: deleting a snapshot the server does not have answers 404** (#677, refs #663,
  `internal/cloud/pve/snapshot.go`, `internal/cloud/pve/volume.go`, `internal/platform/project/cloud_writes_pve.go`,
  `docs/cloud-integration.md`). `DELETE_SNAPSHOT` with a name the server does not have started the delete task at
  Proxmox, the task failed, and the answer was `502` "The compute backend is unavailable". The snapshot is now looked
  up first and a missing one answers `404` with the server and the name; Proxmox is not asked to delete it. An empty
  name and `..`, which this action did not validate, answer `404` the same way. This holds for the API, the customer
  console and the MCP tool `delete_server_snapshot`, which share the one function. `ROLLBACK_SNAPSHOT` with such a
  name still answers `409`, as do `RESTORE_BACKUP` and `DELETE_BACKUP` with a backup that is not the server's. Checked
  against a fake Proxmox API (`TestDeleteServerSnapshotMissingIsNotFound`, `TestSnapshotGuards`, `TestPVEVolumeErr`)
  and by the case added to the test of the customer console's defect D8 (`TestCustomerConsoleAcceptanceDefects`),
  which runs in the integration step of the CI job `go-test`. Not verified on a lab.
- **Proxmox: two refusals of a create say what to send** (#677, refs #663, refs #661,
  `internal/platform/project/cloud_writes_pve.go`). A volume create with a `sizeGiB` of 0 or below answered `400`
  "sizeGiB is required", although the field was sent; the message is now "sizeGiB is required: a whole number of at
  least 1". A create of a resource type the Proxmox provider does not offer (a database or a Kubernetes cluster sent
  with no `serviceId`, for example) answered `400` "resource type ... is not supported on a Proxmox provider"; the
  message now ends with "name the service that offers it with serviceId". The statuses are unchanged.
  `TestPVECreateUnsupportedTypeNamesServiceID` holds the new ending (integration step of the CI job `go-test`).
- **MCP and API reference: six descriptions say what the API does** (#677, refs #663,
  `internal/platform/mcp/tools_client.go`, `docs/api.md`). No behaviour changes.
  - `create_server_snapshot` gave the name as a letter and then 2 to 40 characters, where the API takes 2 to 40 in
    all.
  - `create_volume` did not list the optional `name` (at most 64 characters) or the least `sizeGiB`.
  - `enable_server_protection` did not say that a provider that cannot protect servers refuses with `409` and the
    reason, or that a server's `data.server.protection` is absent while protection is off;
    `disable_server_protection` did not say that it changes nothing on a server that is not protected.
  - `delete_volume` and `docs/api.md` now say what a server's delete does with its data volumes: a plain delete keeps
    them as detached volumes, still billed and counted in the disk quota, and `?deleteVolumes=true` destroys them
    with the server. `docs/api.md` adds that a kept volume has a new id, and did not name `deleteVolumes` before.
  - `server_action` now says that the call answers when the action is over: a STOP waits up to 60 seconds for the
    guest and then powers it off, and a soft REBOOT answers `409` after about 60 seconds when the guest does not
    react.
