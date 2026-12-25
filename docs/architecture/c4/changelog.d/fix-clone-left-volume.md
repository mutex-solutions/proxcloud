## 2026-12-25: a clone goes past a volume that stands under a free VM ID (no new element)

**What changed**
- Proxmox client (`internal/cloud/pve/leftvolume.go`): `LeftVolume` knows a task that ended because a volume with the VM ID in
  its name is on the storage already. `PassOver` proves that nothing of that try is under the ID any more and logs the volume;
  `NextID` and the new `FreeVMID` then answer another number that Proxmox says is free, for an hour in this process.
  `cloneRetry` (servers, load balancer appliances, rebuilds), images made from a server and imported ones go on under that
  number, ten times at most (`PastLeftVolumes`).
- A VM that a failed build, image, test or import made, and the holder VM of detached volumes, is removed with the disks its
  config names only (`DeleteVMConfigDisks`), no longer with every volume of its ID. The delete of a server is as it was
  (`DeleteVM`): it takes every volume of the server's ID along.
- An image of a server looks before each clone whether the server is still the one it was asked for.
- Managed platform (`internal/platformlife`): the seed records another VM ID for the same generation (`pastLeftVolume`), and the
  tenant path test takes another one. The message of a machine that Cluster API's provider gave up on such a volume names it.
- Template import and smoke test (`internal/templateupdates`): both take their VM ID from `FreeVMID`. The smoke test and the
  tenant path test give a clone without a cloud-init drive one in a write of its own, before the rest of its settings.

**Why**
- `/cluster/nextid` reads the guests, not the storages. One cloud-init drive that a failed clone could not free ended every
  create of the Proxmox cluster until somebody freed it. The volume can be somebody's disk, so it is reported, and a clone that meets it does not free it.

**Diagrams updated:** `c4-code.md`, the sequence of a server create.
