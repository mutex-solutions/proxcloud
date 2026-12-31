### Fixed

- Opt-in Vault metering no longer counts an inventory check that crosses a sampling boundary as proof of a full hour.
  The verified count remains available for display. Rates and defaults are unchanged (`internal/cloud/vault_meter.go`).
