### Upgrade notes

- **A site that updates has to do nothing.** No VM, disk or setting is touched. A server that ended in `ERROR` on such a volume
  before the update stays so: delete it and create it again.

### Fixed

- **One disk that a failed clone left behind no longer stops every new server of the site.** When a clone fails, Proxmox frees
  the disks it made, and on a busy shared storage that can time out too. A volume such as `vm-118-cloudinit.qcow2` then stays while no
  VM has the ID 118, Proxmox gives 118 to every later create, and each one ended in `ERROR` with "The server could not be created. Create it
  again; if it fails again, contact support." Now the clone is made again under the next free ID, and the API does not take that ID
  again for an hour. The same holds for load balancers, rebuilds, images made from a server and imported ones, the first machine of the managed
  platform, its tenant path test, and the import and the smoke test of a template.
- **The volume stays where it is, and you can see it.** It may be a disk somebody wants. The API log has a warning with the VM ID,
  the volume, the storage and the node. Look at it soon: once the hour is over, a server can get the ID, and the delete of a server
  takes every volume of its ID along, as before. How to check that nothing uses it, and to free or to keep it:
  [A volume left under a free VM ID](docs/cloud-integration.md#a-volume-left-under-a-free-vm-id).
- **Machines that Cluster API makes still stop on such a volume**: those of the managed platform and the nodes of customers' clusters. The
  message of a platform run now names the volume to free.
- **The VMs the portal makes for itself take only their own disks along when they go.** When a server, an image, an import or a
  test failed, or a detached volume left its holder VM, the portal deleted that VM together with every other volume that had
  the VM's ID, also one that was there before.
- **An image of a server is made of that server only.** The portal looks right before the copy starts. When the server was deleted
  or replaced meanwhile, the answer is 409 and nothing is copied.
