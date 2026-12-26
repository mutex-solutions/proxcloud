## 2026-12-27: Repair Linux on a staged disk copy

**What changed**
- The migration worker verifies the CD before copying and boots it without a network card. It saves each guest command and checks the stopped VM after removing the CD. For UEFI it keeps the variables disk with the guest.

**Why**
- An interrupted repair may leave the disks unusable. Retry copies them again instead of repeating a command on the same disks.

**Diagrams updated:** `c4-code.md` describes the worker. No new container.

**Not verified:** a live Proxmox repair.
