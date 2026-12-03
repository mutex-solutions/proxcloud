## 2026-11-30: one writer at a time for the cluster's firewall file, and its size for the operator (no new element)

**What changed:** no component or container. The relation "API to Proxmox VE" gains a rule for the cluster's firewall
file, and the admin API gains one read.

- `pve.Client.do` (`internal/cloud/pve/client.go`): every write under `/cluster/firewall/` (groups, their rules, the
  cluster's rules, IP sets, aliases, options) waits for the provider's one writer slot (`clusterFirewallLocks`, per
  endpoint list, per API process), whoever sends it: the tenant handlers, the isolation and sandbox writers, the
  worker firewall, and later the member sets. A `500` whose reason is Proxmox's own lock timeout is sent again (three
  tries, a second apart); then `pve.ErrFirewallBusy`, a `ConflictError` ("try again", `409` for a tenant). The
  security group create maps it like the other group writes (it answered `502`).
- `pve.Service.FirewallFileLines` and `GET /api/v1/admin/service/{id}/firewall-size` (`admin:service:read`): the rules
  and set entries of the whole file, read live; the admin provider page's Quota tab shows it with a warning above
  `pve.FirewallFileWarnLines` (5,000).
- `SecurityGroupSyncProvider.Group`: after a rule add, edit or delete the handler reads back that group alone.
- Tests: unit `TestClusterFirewallWritesGoOneAtATime`, `TestClusterFirewallLockTimeoutIsTriedAgain`,
  `TestFirewallFileLinesCountsTheWholeFile`; integration `TestSecurityGroupWriteMeetsAFirewallLockTimeout`,
  `TestSecurityGroupRuleWriteRereadsOnlyItsGroup`, `TestAdminFirewallFileSize`; admin mock e2e (two Quota tab tests
  in `provider-connection.spec.ts`).

**Why:** the firewall spike of v0.14.0 (V8) measured that every write and every node's cycle costs in proportion to
the file's size, and that four writers at once make Proxmox time out its lock. The per-project lock of the limits
does not keep two projects apart. The limits stay at 10 and 100.

**Diagrams updated:** none; no element of C1 to C3 moves.
