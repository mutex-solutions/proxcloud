### Fixed

- **Block volumes of managed Kubernetes that were lost with a Proxmox node or store no longer stay billed for ever.** When the
  node is no member of the Proxmox cluster any more, or the store is not defined any more, the next sync closes the volumes
  and logs a warning for each. The release of the cluster and the deletion of the project no longer wait for them, also where they
  already do. A node that is only offline, or that is missing from a list while the cluster's status does not confirm with quorum that
  it was removed, still changes nothing. Neither does a store that is only not offered by a node. A volume of a removed store can
  now be deleted in Kubernetes as well.
- **A stopped VM that a lost answer of Proxmox left behind no longer blocks the deletion of its cluster and project.** The
  deletion destroys such a clone of a worker when nobody has touched it since and the cluster has no machine any more. Every other VM
  that is left stays, and the message names the VM, its node and the command that removes it. A project that is being deleted now
  shows that message.
- **The Proxmox provider deletes a worker that moved to another node while its machine was being deleted.** Before, it took the VM
  for gone and left it running. This is in the source of build `v0.9.2-pc.7`. An installed platform gets it with the
  upgrade to a release that names that build.
