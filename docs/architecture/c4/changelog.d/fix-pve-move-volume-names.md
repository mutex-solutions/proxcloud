## 2026-12-31: Volumes follow their slot when a server changes its node

**What changed:** A volume row names the node, slot and size of its disk. When the server is on another node, the disk name in the row is no longer trusted: one transaction gives each row the disk in its slot, after a move from the portal, in the sync, or before the next action on a volume. If the slots and sizes do not settle it, the volumes of that server are held. A former disk name counts until the server left its node, and the new one from the match; a restore refuses a backup from between.

**Why:** Proxmox names the copies of local disks in slot order. The same name before and after a move can be another volume's data, so a match by name can delete the wrong disk.

**Diagrams updated:** none; the portal, Proxmox and the database keep their relations.
