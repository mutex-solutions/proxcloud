## 2026-11-30: a security group rule can name an ICMP type, more protocols, and a group has a description (no new element)

**What changed:** no component, container, route or relation. Inside "Project API to Proxmox VE":

- New file `internal/cloud/pve/icmp.go`: the table of ICMP type names (`ICMPTypeName`, `ICMPTypeOf`), six entries,
  each a name the lab wrote into a group and read back as a rendered rule.
- `Client.AddFirewallRule` (`internal/cloud/pve/firewall.go`) sends `icmp-type` when the rule has one. `ruleForm`,
  the shared body of group, cluster and VM rules, does not: `rebuildIsolation` posts cluster rules it read from
  Proxmox back, and their body must stay what it was. The plan asked for the key in `ruleForm` "only when set";
  one level up holds the same for a rule that was read with a type on it.
- `SecurityGroupRuleID` (`firewallsvc.go`) fingerprints the ICMP type when set; the id of a rule without one is
  unchanged. `madeOutsideAPI` counts an ICMP type only when the API cannot write it (`foreignICMPType`).
  `listedGroupRule` adds `icmp_type`, `icmp_code`, `icmp_type_name`, each only on a rule that has it.
- `sgRuleFromPayload` (`internal/platform/project/cloud_writes_pve.go`): `icmpType`, `icmpCode` (`sgICMPType`), and
  `sgProtocol`: ten protocols by name or number, stored by name; `vrrp`, `icmpv6` and `ipip` refused by name.
- A group's `description`: checked and stored on the cache row by `pveCreateSecurityGroup`; carried over a fresh
  read by `SecurityGroupSyncProvider.MergeCached` (periodic sync) and `pveCarryRowOnly` (the handler's inline sync,
  beside the volume label). Never sent to Proxmox.
- Tests: unit `TestICMPTypeNames`, `TestOnlyAGroupRuleIsWrittenWithAnICMPType`,
  `TestSecurityGroupRuleIDFingerprintsTheICMPType`, `TestListedGroupRuleICMPType`,
  `TestCarrySecurityGroupDescription`; integration `TestSecurityGroupRuleProtocolsAndICMPTypes`,
  `TestSecurityGroupICMPRuleIsListedAndEdited`, `TestSecurityGroupDescriptionSurvivesASync`, three cases in
  `TestSecurityGroupUpdateRuleRefusesARuleMadeOutside`.
- `docs/api.md`, `docs/cloud-integration.md`.

**Why:** the third change of the firewall work of v0.14.0. "Allow ping and nothing else" could not be said, tunnels
between a project's own servers needed protocols the list did not have, and a group had no text of its own. The
tables are as narrow as the lab run: a tenant's rule lands in the one firewall file every project shares, so a
form whose rendering nobody has seen is refused, not tried.

**Diagrams updated:** none; no element of C1 to C3 moves.
