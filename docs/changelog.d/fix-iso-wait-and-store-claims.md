### Fixed

- A finished ISO download, by URL or from the catalog, waits for its turn when another upload runs on the same Proxmox provider. It was thrown away and had to be downloaded again. A new import is refused with `409` before the download while an ISO copy on that provider is running or not settled.
- A lost or refused answer, a cancelled run or a restart of the API while the two object store disks are created no longer makes object storage unusable on that platform. The run, or **Retry** after it failed, takes the disks it made and creates the missing ones. **Retry** also finishes an installation that an earlier release left in this state.
