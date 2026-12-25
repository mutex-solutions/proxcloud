### Upgrade notes

- **An installed managed platform needs nothing.** Its next upgrade sets the provider build that this release's platform BOM
  names; no machine is replaced for it and no VM is touched. A machine that hangs in `Deleting` because its VM's number went to
  a VM outside the project is finished at the provider's next try after that, and its node group gets the node it lacks: one new VM.
- **On a site of the installer, run `make install` of this release.** `make upgrade` leaves the provider as it is: only stage 50 sets
  its build. Until then such a machine keeps hanging, and nothing else changes.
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
- **A node that is lost is no longer called a virtual machine that could not be created.** When another VM of the project, on another
  Proxmox node, had got the number of a lost node's VM, the cluster page said "Creating the virtual machine failed" and advised to
  change the count. It now says that the node is not Ready, and where **Replace** is when its server was deleted.
