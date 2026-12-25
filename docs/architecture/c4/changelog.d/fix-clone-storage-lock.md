## 2026-12-25: The Cluster API provider for Proxmox makes a clone again that found its storage locked

**What changed**
- `proxcloud-capmox` `v0.9.2-pc.3` (`deploy/capmox/patches/capmox-v0.9.2-clone-retry.patch`) clones a machine again, a minute
  later and up to ten times, when Proxmox ended the clone with the timeout of the storage's lock. It gives up the VM number at
  once and deletes nothing. Every other failed task is final, and the delete never takes a VM without a name for the machine's.
- The run's message for a machine given up names this cause and a way without `kubectl` (`internal/platformlife/cluster.go`,
  `machines.go`, `roll.go`). No new container, call or right.

**Why**
- Proxmox has one lock per shared storage for the whole cluster. Several clones at once on NFS reached its 10 seconds, and the provider
  gave those machines up for good, in a platform run and in customers' clusters alike. The provider is the one place that
  both go through.

**Diagrams updated:** none; `c2-containers.md` (text on `capmox.yml`).
