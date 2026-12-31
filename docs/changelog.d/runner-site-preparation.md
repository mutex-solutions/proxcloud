### Added

- Operators can prepare the dedicated GitHub runner pool and SNAT network before qualification and retry interrupted
  preparation (`POST /api/v1/admin/runners/prepare`, `docs/github-runners.md`). Preparation refuses to apply
  unrelated staged SDN changes, requires the default routing table for SNAT, refuses a range that overlaps a network
  of any node, and succeeds only when every listed node has loaded the runner network. The provider's token needs one
  extra grant, `Sys.Audit` on `/access` (`docs/proxmox-permissions.md`); a refusal names the missing right and the
  command that grants it.

### Fixed

- Runner checks recognize ZFS linked disks only when the parent template and clone match the reservation. Unrelated
  tenant network, ACL and firewall changes no longer invalidate the runner network fingerprint.
