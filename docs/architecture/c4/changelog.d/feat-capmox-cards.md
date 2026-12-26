## 2026-12-26: The Cluster API provider for Proxmox attaches cards of a PCI mapping to a machine

**What changed**
- `proxcloud-capmox` `v0.9.2-pc.5` (`deploy/capmox/patches/capmox-v0.9.2-hostpci.patch`) reads the annotation
  `vm.proxcloud.io/hostpci: "<mapping>:<count>"` of a ProxmoxMachine and writes `machine=q35` and one `hostpciN` for each card into the VM's
  config, with the CPU and memory settings. It leaves that step only when the VM has them, looks again right before the start and writes
  what is missing. A value of another form ends the machine before a VM is made.
- For a machine with cards it asks Proxmox what a live VM was started with (`/pending`) before it takes that VM as ready, and compares
  the SMBIOS UUID on record before it takes a VM as the machine's.
- The token of a cluster with such machines needs `Mapping.Use` on `/mapping/pci/<mapping>`. Nothing writes that row yet.
- The provider's delete stops every VM that has a QEMU process first, also a paused one or one that KVM halted.

**Why**
- The provider's API has no field for PCI devices. An annotation of the machine template is copied to each machine by Cluster API, so
  neither the CRD nor a conversion of stored objects changes.
- All machines of a node group share one template, so the template cannot name one card. Proxmox picks a free one of the mapping at every
  start and reserves it, so two machines never get the same card, and the one that gets none waits with its VM until a card is free or
  the cluster's health check replaces the machine.
- A node template has `onboot=1`, so a node that boots can start a clone that has no cards yet. The config that Proxmox shows of a live VM
  has the settings too that only wait for its next start.
- Proxmox destroys no VM that has a process. A halted VM would have kept its cards, and its machine stayed in `Deleting`.

**Diagrams updated:** none, as no container and no edge changes; `c2-containers.md` (text on `capmox.yml`).

**Not verified:** on a Proxmox node with cards.
