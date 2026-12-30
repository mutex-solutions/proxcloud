## 2026-12-30: ISO hardware profiles and firmware state

**What changed:** The project API intersects operator preferences, exact S4 hardware cells, S6 build checks and bootable storage. The console selects a complete pair. The server job includes firmware in its quota hold and verifies EFI and TPM ownership against storage inventory before boot or cleanup.

**Why:** A node qualified for ISO access is not necessarily qualified for a particular installer and device combination. Firmware state must survive eject and must never become a detachable data volume.

**Diagrams updated:** C3 Proxmox provider components table. Neither physical qualification list has entries.
