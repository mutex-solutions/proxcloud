### Fixed

- **Proxmox can now remove a deleted server's seed ISO on a standalone node.** A backup or restore no longer blocks cleanup for other servers. Sync checks the original upload, the VM's identity and all CD references, then waits at least a day and checks again. It can use the portal token if it sees the full inventory. Otherwise, the cleanup status lists the [required grants](docs/server-seed-safety.md). Older CDs without upload records still need operator inspection.
