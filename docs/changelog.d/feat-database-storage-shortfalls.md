### Added

- Managed databases warn when a volume stays smaller than the billed size for at least ten minutes.
  Operators can compare both sizes under **Clients → Cloud resources → Storage shortfalls**. Billing is unchanged
  ([guide](docs/managed-dbaas.md#when-a-volume-stays-smaller-than-the-billed-size), `internal/cloud/dbaas/diskuse.go`).
  See #1319, See #1314.
