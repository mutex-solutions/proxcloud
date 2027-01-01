### Fixed

- Overlapping Proxmox traffic samples no longer count a public NIC's bytes twice when an older response arrives late.
- A scan that crosses midnight UTC at month end now keeps the previous month's traffic and records later samples in the new month.
- A delayed closing charge no longer bills the next month's traffic when a VM had no traffic record in the closing month.
