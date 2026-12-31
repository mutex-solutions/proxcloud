### Fixed

- After a server is restored from a backup, each volume keeps its name on its own data. Proxmox gives restored disks new names, and two volumes could swap theirs: a detach or delete then hit the other volume.
- The same backup can be restored more than once. Before, the second restore could answer that a volume is not in the backup.
- A volume that a restore brought back is no longer taken for another volume that had the same disk name in a later backup. Restoring that backup is refused, because it would destroy the volume.
- A failed restore says whether the disks are unchanged, gone, or not known. When nothing changed, a server that was running is started again. Before, every failure said that the disks are gone.
- When the portal loses contact during a restore, it holds the server's volumes until it knows which disk belongs to which volume. Detach, delete and other changes answer `409` until then.
- A backup that finished with warnings and could not be labelled is reported as an error. Such a backup cannot be listed or restored.
- A snapshot cannot be named `pending`, which Proxmox keeps for itself. The answer is `400`.

### Upgrade notes

- Let running restores finish before upgrading or rolling back.
- Volume names that were swapped by a restore before this version are not repaired: nothing recorded which disk was which. Check each server that was restored and has two or more data volumes before you delete or detach one of them. In the server, compare the data of each disk with the volume's name in the portal: on Linux, `ls -l /dev/disk/by-id` shows the slot of each disk (for example `drive-scsi2`), and the API returns the slot of each volume as `data.volume.slot`. The Volumes page does not show the slot. The portal cannot rename a volume. Until the names are corrected, go by the slot and not by the name when you detach or delete. An operator can correct them in the database: see [names swapped by a restore](docs/vm-inventory-safety.md#names-swapped-by-a-restore). After the names are corrected, take a new backup. A backup that is older than the earlier restore swaps the corrected names again: after you restore such a backup, check the names again before you detach or delete a volume.
- If a volume stays held after a restore, see [volumes held after a restore](docs/vm-inventory-safety.md#volumes-held-after-a-restore).
