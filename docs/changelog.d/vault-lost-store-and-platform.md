### Fixed

- A Vault restore from an exported copy now ends when the internal object store was lost. The recovery makes the
  backup bucket and its two users again and puts the journal back from the copy. When the journal had entries from
  after the export, every project stays closed until its Vault administrator has reviewed it.
- A managed platform with a Vault can be removed when its seed VM and its platform cluster are lost for good. It takes
  its own text, `remove <name> and its lost platform`, and deletes nothing while the seed VM exists or the cluster
  answers. What is on a Proxmox host that is offline is listed as not checked.
- The Vault documents now say when a recovery case can be abandoned, where a project reviews its Vault after a
  restore, and that one lost voter of three cannot be replaced alone.
