## 2026-11-30: a security group rule can allow the members of a group; group deletes and attaches share one lock (no new element)

**What changed:** no component, container or route. One relation gains a kind of object: "Project API to Proxmox VE"
now also writes cluster IP sets for security groups (until now only the sandbox firewall wrote cluster IP sets).

- New file `internal/cloud/pve/memberset.go`. A rule's remote can be a group of the same project: the members are
  kept in the cluster IP set `<group id>-m` (comment `st:<project>:members:<group name>`), the rule's remote is
  `+dc/<set>`. `RemoteGroupRef` and `RemoteGroupOf` are the only two places that form or read that name.
  `ensureRuleRemote` (called by `SGAddRule` and `SGReplaceRule` before the write) resolves the group against
  Proxmox, refuses a member without an assigned address, and makes and fills the set. `ReconcileMemberSets` is the
  provider sync's pass; `RemoveMemberAddresses` takes addresses out of every set of a project.
- Two new fields on `pve.Service`, both wired in `cmd/api`: `FirewallLock` (`lock.ShedLock.Wait`, one name per
  provider, `pve-firewall-<service id>`) and `MemberAddrs` (`project.MemberAddrs`: the allocation rows of table
  `pvePublicIp`, `net0` rows per vmid and the worker addresses of a cluster's reservation). Without `MemberAddrs` a
  rule by group is refused; without `FirewallLock` (tools, tests) the lock is a slot in the API process
  (`groupLocks`).
- Under that lock now: `AttachSecurityGroup`, `DetachSecurityGroup`, `DeleteSecurityGroup`, `SGAddRule`,
  `SGReplaceRule`, `SGDeleteRule`, `DeleteProjectSecurityGroups`, `DeleteWorkerGroup`, `UnsecureClusterWorkers`,
  the create-and-fill of the default group and of a cluster's group, the group attach of `CreateServer`
  (`attachNewServer`, which looks the groups up again after the clone), `ReconcileMemberSets`.
- `DeleteSecurityGroup` reads every VM of the pool itself (`groupUsers`, all named in the refusal) and refuses a
  group a rule of another group names (`refuseNamedGroup`); `SecurityGroupInUse` and the handler's call of it before
  the delete are gone.
  `DeleteProjectSecurityGroups` is: every VM's references, all rules, the groups, the sets.
  `DeleteWorkerGroup` (a cluster's release, in the background) deletes the rules that name the cluster's group
  first.
- `project.PublicIPRepo` has a second hook, `leave`, beside `guard`: `release` and `ReleaseIfUnchanged` call it for
  `net0` and reserved rows before a row is deleted, and an error keeps the row.
- `sgRuleFromPayload` takes `remoteGroupId`; `listedGroupRule` lists `remote_group_id` for a set of one of the
  project's own groups; `SecurityGroupSyncProvider.NamesMembers` tells the sync whether a project has such a rule.
- `Client.DeleteClusterIPSetEntry` (`firewall.go`).
- Tests: unit `internal/cloud/pve/memberset_test.go` (thirteen tests, one of them a whole tenant life run once per
  Proxmox call with that call failing), `TestKamajiWorkerAddresses`; integration
  `test/integration/security_group_remote_test.go` (three tests).
- `docs/api.md`, `docs/cloud-integration.md`.

**Why:** the fourth change of the firewall work of v0.14.0, built the way the lab run of 2026-11-30 decided. A
rule that names a missing set is dropped and everything else goes on working, so member sets are cluster sets and
the order is set before rule, rule before set. A server that names a missing group stops every firewall update on
its node, silently, so the look at the servers and the delete became one step under a lock that every attach
takes. On a DHCP zone a guest sent from a member's address in 40 of 40 tries, so membership there is refused, not
approximated.

**Diagrams updated:** no element of C1 to C3 moves. `c2-containers.md`: the proxmox-firewall row of the Proxmox
table names the member sets.
