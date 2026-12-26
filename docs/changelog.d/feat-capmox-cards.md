### Upgrade notes

- **Provider build `v0.9.2-pc.5` replaces no node.** It comes with the release whose platform BOM names it, and only the
  provider itself restarts then. Machines without cards stay as they are, with one exception: a machine that hung in
  `Deleting` because its VM was paused or halted is finished, and its VM is stopped and destroyed.

### Added

- **The Cluster API provider for Proxmox can attach cards of a PCI mapping to a machine** (`proxcloud-capmox`
  `v0.9.2-pc.5`, `deploy/capmox`, from v0.19.0). The annotation `vm.proxcloud.io/hostpci: "<mapping>:<count>"`, which the
  cluster chart writes from 0.3.3 on for a node group with `machineGPUs`, gives the VM the machine type q35 and its
  cards before the first start. Proxmox picks a free card at every start. The provider never starts such a VM without
  its cards: with no free card, or on a node that lost its entry in the mapping, the machine shows Proxmox's text and
  tries again on the same VM, until the cluster's health check replaces it (30 minutes by default, in node groups of two
  or more machines). This is the provider alone: the portal still refuses a node group with a GPU flavor.
  Not run with a card yet ([docs](docs/managed-services.md#cards-for-a-machine)).

### Fixed

- **A machine whose VM is paused, or that KVM halted on an error, can be deleted** (provider build `v0.9.2-pc.5`). The
  provider did not stop such a VM first, Proxmox refused to destroy it (`VM <id> is running - destroy failed`), and the
  machine stayed in `Deleting`.
