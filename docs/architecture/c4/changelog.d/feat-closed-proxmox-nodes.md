## 2026-12-31: Proxmox placement excludes closed nodes

The API binds each Proxmox client to its provider's closed nodes in `metal_hosts`. Each replica reads the committed list from PostgreSQL without caching it. Placement omits those nodes, and the client checks the destination again before uploading an image, creating a VM, allocating a disk, migrating or setting up replication. If the list cannot be read, placement fails.

The CSI gateway applies the same check to node and storage discovery and before reserving a new disk. VM inventory, metering and cleanup still see the whole cluster. An active or closed host prevents provider deletion.
