## 2026-12-31: First qualified build for customer ISOs

**What changed:** The release-owned S6 and S4 lists name one Proxmox build with its four BIOS and UEFI device pairs. The node check also requires minimum versions of `qemu-server` and `libpve-storage-perl`. The server job writes the boot order in a call of its own after the CDs are attached, reads it back and compares it exactly before the first start. ISO servers use the CPU type `host`.

**Why:** The version endpoint names the Proxmox manager only, while these two packages decide how a CD is opened. Proxmox applies the parameters of one call in random order and adds each new CD to the previous boot order, so an order sent together with the CDs was often lost.

**Diagrams updated:** C3 Proxmox provider components table.
