## 2026-11-30: security groups refuse what cannot be enforced and list rules as they are (no new element)

**What changed:** no component, container, route or relation. Four behaviours inside "Project API to Proxmox VE":

- `pve.Service.AttachSecurityGroup` (`internal/cloud/pve/firewallsvc.go`) refuses a load balancer's VM itself
  (`refuseAppliance`). Until now only the handler's `pveApplianceGuard` did.
- `pve.Service.DetachSecurityGroup` deletes the VM's rule with the digest of the list the position was read from,
  reads the list again before each further delete, and turns Proxmox's "detected modified configuration" into a
  `ConflictError` (`409`). At most 8 passes.
- `listedGroupRule`: the rule rows of `SecurityGroupSyncProvider.List` carry `action` (not ACCEPT), `enabled: false`,
  `macro`, `source_port`, `local_ip_prefix` and Proxmox's own direction word, each only when it applies. A rule
  made with `ADD_RULE` keeps its seven keys, and so do the platform's own rules but one: the rule for LoadBalancer
  Services in a Kubernetes cluster's group (`WorkerFirewall.rules`) names the MetalLB addresses as its destination,
  so that group's cache row gains `local_ip_prefix` on it at the first sync (`TestListedGroupRuleOfThePlatformGroups`).
  `madeOutsideAPI` counts a rule that is switched off, so `UPDATE_RULE` refuses to edit one.
- `sgRuleFromPayload` (`internal/platform/project/cloud_writes_pve.go`) refuses an IPv6 `remoteIpPrefix`,
  IPv4-mapped forms included, with a `400` of its own.
- Tests: unit `TestAttachSecurityGroupRefusesAnAppliance`, `TestListedGroupRule`; integration
  `TestSecurityGroupDetachSendsTheListDigest`, `TestSecurityGroupListsARuleMadeOutsideAsItIs`,
  `TestSecurityGroupRefusesAnIPv6Remote`, one more case in `TestSecurityGroupUpdateRuleRefusesARuleMadeOutside`.
- `docs/api.md`, `docs/cloud-integration.md`.

**Why:** the second change of the firewall work of v0.14.0, ahead of rules that name a group and of the outbound
switch per server. Each of the four was a place where the product's answer and Proxmox's state could differ: a
group on a VM whose rules the platform rewrites, a delete that hit the wrong rule, a DROP shown as an opening, a
stored rule for an address family no network has.
