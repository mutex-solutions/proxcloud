### Changed

- **The per-minute Proxmox state sampler reads each VM once a pass.** A site's check (2026-12-01) counted about 80
  GETs a minute against Proxmox for three tenant VMs: the SERVER and IMAGE inventories and the incident observation
  of one pass each read every VM's config, pending list and `/access/permissions` again, before and after their
  proofs. One pass now reads each VM's config (current and merged), its pending list and each permission path once;
  the VM page, the pool, the node lists, the ACL tree and free VMIDs are still read by every proof. A counting fake
  with three VMs and the observation on: 107 GETs a pass before, 44 after. A VM that appears, goes, moves, locks, or
  changes name, tags, size or power during a pass still fails that pass; a config edit alone, or a role edited without
  an ACL change, during a pass is read by the next one. The 15-minute sync and the proof that releases a public address
  read everything fresh, as before.
