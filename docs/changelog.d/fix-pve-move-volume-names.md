### Fixed

- After a server moves to another node, each volume keeps its name on its own data. Proxmox renames disks on local storage in a move, and two volumes could swap theirs: an extend or delete then hit the other volume. This covers moves from the portal, from Proxmox itself, by HA and by a drain.
- Before a volume is detached, attached, extended, changed or deleted, the portal checks that the disk is still the volume's. After a move that it had not seen yet, it answers `409` once and asks to refresh.
- When the portal cannot tell which disk holds which volume, it holds the volumes of that server and answers `409`. The API log tells the operator which disk belongs in which slot.
- A backup taken after a move, before the portal had matched the volumes, is not restored when disks got other names: the answer is `409`, because the restore could swap two volumes. The same holds for a backup taken while the end of a restore was not known. Older and newer backups can be restored.
- A server with a Kubernetes volume on local storage attached is no longer moved from the portal, because the move would rename that disk. Drain the machine first.

### Upgrade notes

- Volumes that were swapped by a move before this version are not repaired, and the portal cannot find them. Servers with two or more data volumes that were moved between nodes with local storage can be affected. The audit log and the `qmigrate` tasks in Proxmox name the moves. Compare the size and content of each disk with its volume before you extend, detach or delete one: see [names swapped by a move](docs/vm-inventory-safety.md#names-swapped-by-a-move).
- Let running moves finish before upgrading.
- If volumes stay held after a move, see [volumes held after a move](docs/vm-inventory-safety.md#volumes-held-after-a-move).
