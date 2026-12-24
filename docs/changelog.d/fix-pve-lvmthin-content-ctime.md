### Upgrade notes

- **On LVM or LVM-thin, the release of a deleted cluster that was stuck on its block volumes goes on after the upgrade
  and deletes them** (#1268), `Retain` PersistentVolumes included: with the release job in the first 24 hours after the
  cluster's deletion, later with the next provider sync (without the job scheduler, the next one you start), or when
  its project is deleted. Copy what you still need off those disks before the upgrade. There is no list of such
  clusters. Read from the code, not run on an installation; the string was seen on LVM-thin, and plain LVM sends it by
  Proxmox's source.
- **Bills for clusters' block volumes on LVM or LVM-thin can change with the first provider sync after the upgrade**
  (#1268), because the portal can compare them with the store again. The volumes of a cluster whose release was stuck
  were billed until now, except those whose creation or deletion was not finished, and so was a volume whose disk is
  gone. A missing disk stops being billed at the first sync, and a stuck cluster's volumes at the first sync after
  their deletion (without the job scheduler, start two). Nothing is credited. A volume whose creation was never
  confirmed, but whose disk exists, is billed from its creation, at most from the start of the current billing month. A
  volume whose recorded size is wrong is billed at the size Proxmox reports from then on. Read from the code, not run
  on an installation.

### Fixed

- **The content of an LVM-thin store can be read** (#1268, `internal/cloud/pve/storage.go`). Proxmox VE sends the
  creation time of such a volume as a string, and one such row made the portal refuse the whole list. The platform's
  Check then warned that the content of the boot store "could not be listed" and did not name the other VMs' disks on
  it. Everything else that lists a store's content through the same call reads the string too, among it the deletion of
  a cluster's block volumes, the check of the billed block volumes against the store, the platform's Remove and the
  deletion of a withdrawn template.
