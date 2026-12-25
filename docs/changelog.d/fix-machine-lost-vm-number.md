### Upgrade notes

- **An installed managed platform needs nothing.** Its next upgrade sets the provider build that this release's platform BOM
  names; no machine is replaced for it and no VM is touched. A machine that hangs in `Deleting` because its VM's number went to
  a VM outside the project is finished at the provider's next try after that, and its node group gets the node it lacks: one new VM.
- **On a site of the installer, run `make install` of this release.** `make upgrade` leaves the provider as it is: only stage 50 sets
  its build. Until then such a machine keeps hanging, one that meets a left disk is given up as before, and nothing else changes.
- **A disk that a failed clone left stays on the storage: free it.** The provider steps over it and never deletes it. A customer's
  new server on that storage does not step over it: each one gets the number again and fails with "The server could not be created",
  until the disk is freed. [How to find, check and free it](docs/managed-services.md#a-disk-that-a-failed-clone-left). A machine that
  was given up for it before the update stays so: replace it.
- **Do not take a worker's VM out of its project's pool to keep it.** While the cluster's token can still read the VM, the delete of
  its machine destroys it, as before. When it cannot, the machine now counts as gone: the VM is left as it is, and its address can go
  to the next machine.

### Fixed

- **A node whose server was deleted can be replaced, also when Proxmox gave the VM's number to somebody else's VM.** The token of a
  customer's cluster has rights on the project's pool only, so the Cluster API provider for Proxmox was refused the look at
  that VM (403) and tried again for ever: the machine stayed in `Deleting`, **Replace** had no effect, and a delete of the cluster
  would have hung too. `proxcloud-capmox` `v0.9.2-pc.4` (`deploy/capmox`) then asks the project's pool. When the pool answers and
  does not list the number, the machine's VM is gone: the deletion ends and no VM is touched. When the pool cannot be read or its
  answer is not whole, nothing changes, and the provider's log says why. How to end such a deletion by hand:
  [A worker that does not join](docs/managed-k8s.md#a-worker-that-does-not-join).
- **A machine is no longer given up for a disk that an earlier, failed clone left.** A clone that found its storage locked could
  leave its cloud-init drive, and the next machine that Proxmox gave the same number ended for good, even hours later:
  `clone failed: disk image '…/vm-111-cloudinit.raw' already exists`. `proxcloud-capmox` `v0.9.2-pc.4` clones such a machine again a
  second later, on storages with files, LVM, LVM-thin, ZFS and RBD, and counts these clones with those that found the storage
  locked, ten at most. Each clone that is made again takes a number the machine has not failed with, and no machine gets number 9999
  any more, which the volumes of databases and clusters carry and whose VM the provider refuses to delete.
- **A machine whose number another VM got at the same moment is cloned again too.** Proxmox reserves no number, so a server that a
  customer creates in the same second can get it. `v0.9.2-pc.3` gave the machine up for that; `v0.9.2-pc.4` clones it again under
  another number, as the portal does with servers.
- **A machine is not cloned twice when the provider could not store the number of its VM.** It stores the number before it asks
  Proxmox for the clone, so it knows its VM, and when to clone again or to stop, also when a later write is lost. When Proxmox gave no
  answer to a clone, the next one is made a minute later under another number, ten at most.
- **A node that is lost is no longer called a virtual machine that could not be created.** When another VM of the project, on another
  Proxmox node, had got the number of a lost node's VM, the cluster page said "Creating the virtual machine failed" and advised to
  change the count. It now says that the node is not Ready, and where **Replace** is when its server was deleted.
