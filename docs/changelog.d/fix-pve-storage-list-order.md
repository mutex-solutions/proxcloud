### Fixed

- **The first-boot CD of a deleted server stayed on its store** when the store allows more than one content type or names
  more than one node. The CD holds the customer's user-data. The cleanup said `seed storage definition changed` although
  nobody changed the store: Proxmox lists the content types and the nodes in another order in every answer. The next syncs
  now remove those CDs, also the ones made before the upgrade. A store that really changed still keeps its CDs.
- **A server delete that must refuse when backups exist** (`ifNoBackups`, used by Terraform and Pulumi) no longer fails at
  random with `503` on a backup store with several content types or nodes.
- For the same reason these failed at random, and no longer do: attaching, installing from or removing an uploaded ISO on a
  shared store limited to several nodes, the protection state of servers on shared disks, and the check of a reviewed
  runner site with several nodes.
