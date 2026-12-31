## 2026-12-31: ISO media with moves, protection and provider removal

**What changed:** A server keeps its attached ISO through a move when the target node is qualified, and under protection when every node HA can use is. The exact file is read from each of these nodes. EFI and TPM disks count as disks of a protected server. The removal of a provider and the admission of an ISO row take the same transaction lock.

**Why:** Only node-local media ties a server to its node, but Proxmox relocates a protected server without asking the portal. A provider that is gone cannot settle or remove its ISO copies.

**Diagrams updated:** C3 Proxmox provider components table.
