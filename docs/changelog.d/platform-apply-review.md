### Fixed

- Routine Proxmox provider sync no longer invalidates GitHub Builds qualification when the connection, firewall policy and enforcement result are unchanged.
- Managed Services Apply, Retry and upgrade starts refuse settings saved after the operator’s review and refresh the plan instead of starting an unreviewed run.
- Sites with RUN-only template builds can apply or retry a sandbox worker increase even when existing workers are full and new workers are missing or not yet secured. New builds still require verified capacity on a secured worker.
