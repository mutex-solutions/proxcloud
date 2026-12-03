## 2026-12-01: an outbound filter per server (no new element)

**What changed:** no container, route or relation; one collection and one sync step. Inside "Project API to
Proxmox VE":

- `internal/cloud/pve/egress.go`: `DenyEgress` (the platform's DNS rules on the VM, comment `proxcloud:egress`, UDP
  and TCP 53 to `EgressResolvers`; then `firewall=1` on every NIC; then `policy_out=DROP`), `AllowEgress`
  (`ACCEPT` first, then the rules), `ReadEgress` (the sync's check), `EgressTarget` (refuses a worker and a load
  balancer's VM inside the service), `GroupServers` (the "N of M" of an outbound rule's answer; N counts only a
  record whose last read found the server filtered). `setEgressRules` also removes a second copy of a platform
  rule, so a duplicate (a create and the sync's repair adding one at once) cannot keep the sync writing and auditing
  the server on every pass.
  `vmFirewallOptions` lost `policy_out`, so `SecureVM` (every NIC change) keeps it; `CreateServer` writes it from the
  request before the first boot.
- `internal/platform/project/cloud_egress_pve.go`: `SET_EGRESS_POLICY`, the create's `egressPolicy`, the collection
  `server_egress_policies` (what was asked: provider, vmid, the VM's uuid, who, when, the last check), the row's
  `egressPolicy` / `egressEnforced` stamped on read, and `ReconcileServerEgress`, which the provider sync
  (`syncjob.syncProxmoxService`) runs per project: read, and write back a server that does not read as filtered,
  with an audit row.
- Tests: unit `pve/egress_test.go` (both zone kinds, the order of writes, a failed step, the refusals, every other
  write path keeping `DROP`, a create from an image of a filtered server, and a scan that only `egress.go` and the
  platform's own VMs name `policy_out`); integration `TestServerEgressPolicy`, `TestServerEgressSyncRepairs`,
  `TestSecurityGroupEgressRuleSaysWhereItIsEnforced`.

**Why:** the "later" group's egress filtering for servers (plan v0.14.0, FW6). Proxmox holds what is enforced and the
record what was asked; the cache row is neither, because three paths replace its data with a fresh read and a missed
carry would reopen a server. The spike (V4, V6) measured the DNS opening each zone kind needs and that a rebuild, a
resize, a move and a snapshot rollback keep the filter, so the check repairs a restore from a backup and hand edits.

**Diagrams updated:** none (behaviour inside existing components; `c4-code.md` C4.2 table rows).
