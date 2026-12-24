### Fixed

- **Proxmox: deleting a snapshot that is not replicated yet answers `409` and says to wait** (#TBD,
  `internal/cloud/pve/snapshot.go`, `docs/cloud-integration.md`). Right after protection is turned on, Proxmox refuses
  to delete a snapshot of the server until the first copy to the second node is done. The answer was `502` "The compute
  backend is unavailable". It is now `409` "Snapshot ... is still being copied to the second node. Try again after the
  next copy". The snapshot is not changed, before or now. This holds for the API, the customer console and the MCP tool
  `delete_server_snapshot`. Checked against a fake Proxmox API that answers with the sentence Proxmox writes
  (`TestDeleteServerSnapshotNeededByReplication`, `TestCustomerConsoleAcceptanceDefects`).
