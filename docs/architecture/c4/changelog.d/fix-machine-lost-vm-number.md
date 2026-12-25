## 2026-12-25: The Cluster API provider for Proxmox asks a machine's pool when it may not read the VM, and steps over a disk that a clone left

**What changed**
- `proxcloud-capmox` `v0.9.2-pc.4` (`deploy/capmox/patches/capmox-v0.9.2-delete-outside-pool.patch`) makes one more read when it deletes a
  machine and Proxmox refuses the read of the VM (403): the members of the machine's pool, `GET /pools`, with the same token. The
  pool answers and does not list the VM number: the machine is finished and no VM is touched. An answer that is not whole, or about
  another pool, counts as none. A machine deleted before the provider had looked at its new VM waits a minute first; an annotation
  on the ProxmoxMachine keeps the time. No new right: `ProxCloudCAPI` holds `Pool.Audit` on that pool already.
- The same build (`deploy/capmox/patches/capmox-v0.9.2-clone-left-disk.patch`) clones a machine again when Proxmox ended the
  clone because the cloud-init drive of its VM number was on the storage already, or because another VM got the number at the same
  moment. Each clone that is made again takes a free number the machine has not failed with, and none takes 9999, the number of the CSI
  volumes. One annotation on the ProxmoxMachine (`vm.capmox.cluster.x-k8s.io/clones`) keeps the failed numbers, the last text and the
  time of the next clone, and the number of a clone before Proxmox is asked for it: one more write to the Kubernetes API for each
  clone, two for one that Proxmox refuses. The controller makes no look for these writes alone, so it still asks less and less often
  for a clone that is refused. One more read, `GET /cluster/nextid?vmid=`, which every token may do. The drive that was left is never
  deleted.
- The status sync calls a machine that had its node `node_not_ready`, not `vm_create_failed`, when the provider has given it up
  (`internal/cloud/kamaji/progress.go`).

**Why**
- A customer's cluster has a token with rights on its project's pool only. When a worker's VM was deleted outside Cluster API and its
  number went to a VM elsewhere, the provider could not tell the two apart, and the machine and its cluster stayed in
  `Deleting` for ever. Membership of the pool is what makes a VM the project's everywhere else in the product.
- A clone that times out on the lock of its storage can leave its cloud-init drive, whose name is made of the VM number alone.
  Proxmox gives the lowest free number to the next VM, so another machine was given up for it hours later.
- The provider stores a machine in three requests. When the one with the VM number was lost, it made a second clone under the same
  number and lost count.

**Diagrams updated:** none; `c2-containers.md` (text on `capmox.yml`).
