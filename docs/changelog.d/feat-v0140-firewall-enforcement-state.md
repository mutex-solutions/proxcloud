### Added

- **A site whose Proxmox firewall is not enforcing is reported.** Test connection refuses a cluster whose
  datacenter firewall is off or whose nodes run the legacy iptables firewall, but only when the provider is saved:
  switched off later, no security group, address filter or tenant isolation rule was applied and nobody was told.
  The services sync now reads both on every cycle for every enabled Proxmox provider and stores
  `config.firewallEnforced {ok, reason, at}` on the provider. A change is one `ERROR` log line
  (`alert=pve_firewall_not_enforced`) and one audit event (`FIREWALL_NOT_ENFORCED`, then `FIREWALL_ENFORCED` when the
  site enforces again), not one per pass. The provider's page in the admin console shows a red row with the reason,
  and the service a project's console reads (`GET /project/{id}/service`) carries `firewallEnforced: {ok, at}`
  without the reason, for the warning the client console shows from a later change. Nothing is refused and nothing
  is repaired; a site that cannot be asked keeps its last state; a rule that is not the product's does not change
  it. A site that enforces sees one new key on its provider and nothing else. A third reading comes from the
  firewall spike: a VM whose rule list names a security group the cluster does not hold stops every firewall
  update on its node, silently (Proxmox answers 200 and keeps the node's last rule set), so the sync also reads
  every VM's rule list and such a VM turns the state red with the node and the VM named. A rule of the product's
  groups that names an IP set that is gone only loses that rule: it is `config.firewallEnforced.warning`, a note
  on the provider's page and one `WARN` line, and the state stays ok. `docs/api.md`,
  `docs/cloud-integration.md`.
