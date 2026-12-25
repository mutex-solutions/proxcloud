## 2026-12-25: The Cluster API provider for Proxmox asks a machine's pool when it may not read the VM

**What changed**
- `proxcloud-capmox` `v0.9.2-pc.4` (`deploy/capmox/patches/capmox-v0.9.2-delete-outside-pool.patch`) makes one more read when it deletes a
  machine and Proxmox refuses the read of the VM (403): the members of the machine's pool, `GET /pools`, with the same token. The
  pool answers and does not list the VM number: the machine is finished and no VM is touched. An answer that is not whole, or about
  another pool, counts as none. A machine deleted before the provider had looked at its new VM waits a minute first; an annotation
  on the ProxmoxMachine keeps the time. No new right: `ProxCloudCAPI` holds `Pool.Audit` on that pool already.
- The status sync calls a machine that had its node `node_not_ready`, not `vm_create_failed`, when the provider has given it up
  (`internal/cloud/kamaji/progress.go`).

**Why**
- A customer's cluster has a token with rights on its project's pool only. When a worker's VM was deleted outside Cluster API and its
  number went to a VM elsewhere, the provider could not tell the two apart, and the machine and its cluster stayed in
  `Deleting` for ever. Membership of the pool is what makes a VM the project's everywhere else in the product.

**Diagrams updated:** none; `c2-containers.md` (text on `capmox.yml`).
