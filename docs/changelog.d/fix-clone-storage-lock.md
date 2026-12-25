### Upgrade notes

- **A site that updates has to do nothing.** The platform's next upgrade sets the provider build that this release's platform BOM
  names; no machine is replaced for it and no VM is touched. A machine that was given up before the upgrade stays so: replace it as
  its message says. What to set on an NFS storage, and when it changes nothing:
  [Machines on a shared storage](docs/managed-services.md#machines-on-a-shared-storage).

### Fixed

- **A machine is cloned again when its storage was busy.** Proxmox makes the disks on a shared storage (NFS, for example) one
  after the other, and a clone that waits 10 seconds for its turn fails with `got lock request timeout`. With nine
  machines at once two failed so, the Cluster API provider for Proxmox never tried them again, and the platform run ended with
  `machine_failed`. The nodes of customers' clusters go the same way. `proxcloud-capmox` `v0.9.2-pc.3` (`deploy/capmox`)
  clones such a machine again a minute later, up to ten times, under the next free VM ID. It deletes nothing, and every other
  failure stays a failure with Proxmox's text.
- **A machine whose clone had to be made again is configured and started.** The provider left it at a step that every later one
  skips, and reported a VM without its settings as ready. A start that Proxmox refused is asked for again too.
- **A machine that failed is never cloned again by accident, and its deletion leaves the VM alone that took its number.** The
  provider took a VM without a name for the machine's own while the machine had none, and could delete it.
- **The message of a run that ended on this says so**: nothing has to be corrected, and on an apply that is no upgrade a machine of
  a node group can also be made again without `kubectl`, by another size of its group and **Retry**.
