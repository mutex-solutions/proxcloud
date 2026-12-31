## 2026-12-31: Volumes follow their slot through a restore

**What changed:** Before a restore the portal records on the server's row which slot of the backup holds each volume, and marks the volume rows. When Proxmox shows how the restore ended, one transaction gives every row the new disk name of its slot, or leaves all rows as they were. The scheduled sync settles a restore that the API did not follow to its end.

**Why:** Proxmox names restored disks in slot order with the lowest free numbers. The same name before and after a restore can be another volume's data, so a match by name can delete the wrong disk.

**Diagrams updated:** none; the portal, Proxmox and the database keep their relations.
