## 2026-12-31: Management HA backups and replacement

- Stage 40 reconciles the management Barman Cloud Application before applying the portal's backup values, including during database expansion.
- Management scale checks a missing Proxmox VM slot before creation and verifies all three clocks and server states before joining a replacement to a survivor.
