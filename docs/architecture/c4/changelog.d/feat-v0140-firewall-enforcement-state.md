## 2026-11-30: the services sync reports a site whose firewall is not enforcing (sync job, no new element)

**What changed:** no component, container, route or relation. Component "Sync job" gains one pass per Proxmox
provider and cycle.

- `pve.Client.FirewallNotEnforcing` (`internal/cloud/pve/firewall.go`) joins the two reads Test connection already
  makes (`DatacenterFirewallEnabled`, `NodesWithoutNFTables`) into one answer: why the site does not enforce, or "".
- `syncjob.checkFirewallEnforced` (`internal/cloud/syncjob/job.go`, called from `detectProxmoxCapabilities`) stores
  it as `config.firewallEnforced {ok, reason, at}` (`externalservice.PVEFirewallEnforced`,
  `Service.SetPVEFirewallEnforced`: a partial update, as the capabilities). A change is one `ERROR` line
  (`alert=pve_firewall_not_enforced`) and one audit event (`FIREWALL_NOT_ENFORCED`, `FIREWALL_ENFORCED`); a failed
  read keeps the last state. It writes nothing to Proxmox.
- `externalServiceDto` (`internal/platform/project/clientcloud.go`) adds `firewallEnforced {ok, at}` to a Proxmox
  entry of the service list a project's console reads, without the reason.
- After the firewall spike (V9), `FirewallNotEnforcing` also reads every VM's rule list and the rules of the
  product's groups (`missingFirewallRefs`): a VM that names a group the cluster does not hold is a reason (its node
  applies no firewall change at all), a product rule that names a missing IP set is `config.firewallEnforced.warning`
  (one `WARN` line), a foreign one changes nothing. A name missing from the first list counts only if a list read
  after the rules misses it too, so a group or set made while the check reads is not reported.
- The admin console's provider page (`CloudProviderDetailPage.tsx`) shows the reason in a red row and the warning as
  a note.
- Tests: `TestFirewallNotEnforcing`, `TestFirewallMissingReferences`, `TestFirewallStateInTheServiceDTO`, integration
  `TestSyncReportsASiteWhoseFirewallIsNotEnforcing`, admin e2e `provider-connection.spec.ts`.
- `docs/api.md`, `docs/cloud-integration.md`, `docs/proxmox-permissions.md`, the admin guide "Connect a cloud".

**Why:** v0.14.0, FW2 (rule A9, the site part). The two conditions were checked once, at Test connection. With the
datacenter firewall switched off afterwards Proxmox applies no group, no address filter and no isolation rule, and
neither the operator nor a tenant was told. The state is also what a later change reads before it lets a server's
outbound traffic be filtered.

**Diagrams updated:** none; no element of C1 to C3 moves (the row "Sync job" of `c3-components.md` names the pass).
