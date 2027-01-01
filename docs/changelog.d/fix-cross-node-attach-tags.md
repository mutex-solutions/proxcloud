### Fixed

- **A volume on shared storage (NFS, Ceph RBD, shared LVM) can be attached to a server on another node again.** Since v0.4.0 such
  an attach failed with `409` on a Proxmox with its default settings, because Proxmox stores the tags of a VM in
  alphabetical order and the portal expected them in the order it had sent. The volume stayed detached and its data was not touched.
- The failed attach also blocked the project: every later attach, detach and delete of a volume and every delete of a
  server answered `409`. A project that is blocked gets free with the next sync, the next volume action or the
  administrator's poll of the operation. Nothing has to be changed in Proxmox. Then attach the volume again.
- For operators: each failed attach left an empty, stopped VM named `pc-holder-<node>` with the tag `pc-carrier`. It costs a
  VM ID and no money, and the deletion of the project removes it (docs/holder-operation-fencing.md).
- A new detached volume on a storage with `vm-` in its name (for example `vm-data`) no longer blocks the project in the same way.
