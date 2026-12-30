### Fixed

- HA protection counts ordinary disks even when their names contain `cloudinit` and rejects ambiguous platform seed CD
  fields. For ZFS replication, it requires metadata showing every seed store is shared, enabled and active on the source
  and candidate at check time. Seed stores do not consume the replica's disk-space budget. Shared-mode observations
  require current storage evidence for every disk, CD, EFI and TPM dependency on every observed node. These checks do
  not verify ISO existence or ownership and do not change HA activation or shared placement policy.
  Files: `internal/cloud/pve/protect.go`, `internal/cloud/pve/protect_seed_target.go`, `internal/cloud/pve/seed.go`
  and `internal/cloud/pve/observation.go`.
