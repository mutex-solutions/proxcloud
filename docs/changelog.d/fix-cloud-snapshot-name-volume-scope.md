### Upgrade notes

- **A snapshot rollback or delete without a `name` answers `400`, where it answered `404`** (#762, refs #721,
  `internal/platform/project/snapshot_pve.go`). The message is `name is required`. No request that was accepted is
  refused, no stored data changes, and nothing is to be done at the upgrade.

### Fixed

- **Proxmox: two refusals say what was wrong with the request** (#762, refs #721,
  `internal/platform/project/snapshot_pve.go`, `internal/platform/project/cloud_writes_pve.go`,
  `docs/cloud-integration.md`). A `ROLLBACK_SNAPSHOT` or `DELETE_SNAPSHOT` without a `name` read the server's snapshots
  and answered `404` "Server web has no snapshot named " with nothing after "named"; it now answers `400`
  `name is required` before Proxmox is asked. A volume attach whose `serverId` is not a number and reads like a Proxmox
  lock message (`VM is locked`, `can't lock file`) answered `409` "The server is busy with another operation"; the
  mapping of a volume error now looks for a server outside the project before the lock phrases, so it answers `404`
  "Server not found" like any other server the project cannot use. *Test.* `TestRefusalsNameWhatWasSent`
  (`internal/platform/project/cloud_writes_pve_test.go`): both server ids through the real lookup, and four snapshot
  requests without a usable name; each row fails without the change. Not verified on a lab.
