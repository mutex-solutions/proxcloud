## 2026-12-31: Single-server access grants

The customer API exposes a separate shared-server view backed by the cloud inventory. It checks server grants against the current project, organization and membership without opening project routes. Power requests use the project action guards, Proxmox task handling and audit path but return no resource document.

Grant creation locks the project and then the server row. Customer deletion, inventory retirement and bulk retirement remove server grants in the transaction that retires the row. A replacement VM cannot inherit access by reusing a number or name.
