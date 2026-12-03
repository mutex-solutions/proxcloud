## 2026-12-01: no VM ever names a security group that does not exist (no new element)

**What changed:** no component, container, route or relation. Inside "Project API to Proxmox VE"
(`internal/cloud/pve`):

- A lock per provider, held in the API process (`groupLocks`, `Service.lockGroups`, `firewallsvc.go`), taken by
  every path that makes a VM reference a group (`AttachSecurityGroup`; `CreateServer` and the worker firewall pass
  through `addGroupRefs`, which checks the group is there first) and by every group delete (`DeleteSecurityGroup`,
  `DeleteProjectSecurityGroups`, `DeleteWorkerGroup`, `UnsecureClusterWorkers`).
- `DeleteSecurityGroup` reads the users itself (`groupUsers` over `poolFirewallVMs`: every VM of the pool, image
  builds and holders included; an unread one refuses) and refuses with a `ConflictError` naming all of them. The
  handler's own read (`SecurityGroupInUse`) is gone.
- `DeleteProjectSecurityGroups` follows rule A4: every VM's `GROUP` rule naming a project group, then the groups'
  rules, then the groups.
- Tests: unit `groupdelete_test.go` (the refusal, two concurrent loops, the teardown order, a create, a release);
  integration `TestSecurityGroupDeleteNamesEveryServerThatUsesIt`.

**Why:** the firewall spike of v0.14.0 (V9) found that Proxmox deletes a referenced group with a 200 and the node of
a VM that still names it stops applying firewall changes. The check before a delete was in the handler, apart from
the delete, and attach took no lock, so the two could interleave.

**Diagrams updated:** none (behaviour inside existing components).
