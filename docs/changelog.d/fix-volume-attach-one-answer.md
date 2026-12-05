### Upgrade notes

- **A volume attach that names a server id no server has answers `404`, where it answered `409`** (#704, refs #693,
  `internal/cloud/pve/volume.go`). The message is `Server not found`; it was `Server <id> not found`. A client that
  told a missing target from another refusal by the `409` now reads the `404`. No request that was accepted is refused,
  no stored data changes, and nothing is to be done at the upgrade.

### Security

- **Volumes: an attach that names a server the project cannot use gets one answer** (#704, refs #693,
  `internal/cloud/pve/volume.go`). An attach to another server looks its target up in the project's pool. A server that
  is not there now gets `404` "Server not found" whether another project has it or no server has that id; the second
  case answered `409` with a message of its own. The pool check still runs before anything else of the target is read,
  and a server of the project that cannot be used for another reason keeps its own answer. A volume created on a server
  already answered the one `404`. Checked against a fake Proxmox API, in the Proxmox service
  (`TestAttachVolumeOutsideTheProject`, `internal/cloud/pve/volume_test.go`) and through the HTTP router with PostgreSQL
  (`TestAttachAnswersTheSameForAServerOutsideTheProject`, `test/integration/volume_attach_answer_test.go`): both fail on
  the previous `main` for a server id that no server has, and an attach to a server of the project works as before
  ([cloud-integration.md](docs/cloud-integration.md)). Not verified on a lab.
