## 2026-12-31: quota holds for every growth of a Proxmox project

Volume creates and extends, server resizes, restores and rollbacks, network creates and image imports now check the project's quota and write a `pveQuotaReservation` row in one step (`holdPVEGrowth`), like a server create. The row goes once the cached resource row counts the growth, or when the request failed. The document has a new optional field `networks`. No component or connection was added.
