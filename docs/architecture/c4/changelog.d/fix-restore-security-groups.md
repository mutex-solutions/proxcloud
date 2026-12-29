## 2026-12-29: a restore keeps the server's security groups

**What changed**
- Server backups: the restore reads the server's groups before it begins and sets them again, under the firewall lock,
  while the task runs and before the server starts. It holds a lock of the server's own for all of that time
  (`FirewallLock`, one name per server), which adding and removing a group take too.
- Services sync: the read of the site's firewall state also deletes a project VM's reference to a tenant group that is
  gone. It wrote nothing to Proxmox before.

**Why**
- Proxmox restores the firewall file of the archive, and a node applies no firewall change while a VM on it names a
  missing group.

**Diagrams updated:** none, the connections stay the same. Updated the server backups row in `c3-components.md`.
