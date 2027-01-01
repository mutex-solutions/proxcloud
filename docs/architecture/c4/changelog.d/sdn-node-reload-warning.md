## 2026-12-31: Observe node reloads after Proxmox SDN applies

- Provider health sync reads Proxmox's `reloadnetworkall` and node `srvreload networking` tasks with the existing node `Sys.Audit` grant. It matches the node worker to the cluster worker's launch window; a standalone reload, an ambiguous match, or an unreadable task list cannot clear a warning.
- The sync stores only unresolved, sanitized failure summaries on the provider. It clears warnings for absent nodes only from a nonempty cluster membership list, which includes offline nodes. A per-provider database lock deduplicates warnings across portal replicas. Provider details and Test connection show the same finding; the SDN write path does not wait for the observation.
