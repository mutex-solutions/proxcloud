### Fixed

- **Block volumes of managed Kubernetes stay billed and attachable while a shared store is not ready on one node.** The
  sync took one empty list for a deleted disk, which Proxmox also gives on a node whose shared store is not mounted or
  active yet. Now the store must be active on that node and, for a shared store, no other node may list the disk. A node
  that gives no answer, unless Proxmox calls it offline, or no list of its stores, or an empty list of nodes, proves
  nothing. The release of a deleted cluster uses the same rule. Disks that an earlier release dropped come back with the
  next sync that sees them on any node, and bill from then on. When the cluster is deleted before that sync, its release
  deletes them too, and the delete of a cluster with a lifecycle registration waits until they are drained. Both wait while
  Proxmox cannot say whether the disk of a deleted volume is there, but not for a store or node that was removed from
  Proxmox. **New token** and **Check and repair** now also give the gateway's token its rights on the stores of such volumes.
- A volume whose create timed out no longer loses its record when the disk shows up late: the sync adopts the disk after 15
  minutes, and the claim's next retry gets it instead of `volume name is taken`. A create on a shared store now looks for
  the name on every node first, so it never takes over a disk that has no record.
- The release of a deleted cluster no longer leaves a disk behind whose create was still running, or whose record the sync
  was opening again at that moment. It never deletes a disk or closes a record of another cluster that took a dropped name
  meanwhile, and a create that is answered after the release does not bring its volume back. On a file store neither the
  sync nor the release takes a file of the same name in another VM's directory for the cluster's disk.
- Two syncs at the same time, or a sync during a resize, no longer overwrite the newer record of a volume. A failed delete
  no longer opens the record that another delete closed, a sync with an old list no longer opens one that a delete closed
  since, and a sync never bills a project for a record that is another project's by now.
- A sync no longer gives back the size a resize reserved while the disk has not grown yet, so the quota counts the new size
  from the start to the end of a resize. A resize that Proxmox refuses no longer takes back the size of a later one, and
  one that ends in a timeout keeps its size until the sync has seen the disk. Refused retries do not put that sync off. A
  resize to less than the size that counts is refused with a 409, so it cannot run beside a larger one without being
  counted.
- A finished attach no longer blocks the delete of a drained cluster that has a lifecycle registration. The delete asks
  Proxmox for the tasks that nobody polled to their end, those older than an hour too. One on a node that was removed from
  Proxmox no longer blocks after that hour, and one that Proxmox reports only after the delete began is asked for too. An
  old resize among them no longer lowers the size that counts against the quota.
