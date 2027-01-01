## 2026-12-31: An open seed write holds its own VM only

**What changed:** `ServerMutationUnknown` compares the SMBIOS UUID of the VM it is asked about with the one in the seed journal. The inventory proof, the address release, the seed writer, the rebuild and the CD cleanup pass it. An entry or a question without a UUID holds the whole VM number, as before. The journal records the UUID with the pending mark, before the write, and the task of a CD's removal (`removeTask`), so that the sync can settle a removal whose wait was cut.

**Why:** Proxmox gives the number of a deleted VM to the next one. The open write of the old VM stopped the inventory and billing of another project and refused its new servers.

**Diagrams updated:** none. Updated the Seed artifact safety row in `c3-components.md`.
