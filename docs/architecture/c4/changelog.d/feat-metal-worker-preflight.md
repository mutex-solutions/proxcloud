## 2026-12-30: Metal worker preflight

The Admin API asks the project handler for an advisory snapshot. It reads Metal delivery and exact IP ownership from the primary database, takes the existing compute placement and Application locks, compares Kamaji's desired and observed VM capacity, and reads the project EVPN VNet from Proxmox. No binding rows, provider writes, tenant credentials, quota changes or hardware operations are introduced. See the Metal worker preflight entry in `c3-components.md`.
