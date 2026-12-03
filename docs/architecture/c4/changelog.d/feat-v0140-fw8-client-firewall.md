## 2026-12-01: the client console's firewall pages (no new element)

**What changed:** no container, route or relation; the client console (container `web/client SPA`) reads and sends
what the API of v0.14.0 already has:

- `web/client/src/pages/network/SecurityGroupDetailPage.tsx`: the rule form (direction, the API's protocols, ICMP
  type and code, a remote group, the project's networks that qualify for it), the rule list as the firewall holds
  it (`action`, `enabled`, `macro`, `source_port`, `local_ip_prefix`, `icmp_type_name`, `remote_group_id`), the
  answer's "Enforced on N of M". `ruleData` builds `ADD_RULE` and `UPDATE_RULE` from the whole form, so an edit
  sends the rule's ICMP type, code and group back (`UPDATE_RULE` replaces the whole rule).
- `SecurityGroupsPage.tsx`: the group's description at create, refusals in the dialog.
- `ServerDetailPage.tsx`: the outbound switch (`SET_EGRESS_POLICY`, the row's `egressPolicy` / `egressEnforced`).
- `components/firewall-banner.tsx`, `lib/hooks.ts` `useFirewallNotEnforcing`: the banner from `firewallEnforced`
  on the compute service of `GET /project/{id}/service`.
- Mocks and `e2e/security-group-firewall.spec.ts` (axe, light and dark).

**Why:** the "later" group's console PR (plan v0.14.0, FW8): the API's rules by group, ICMP types, protocols,
descriptions, limits, the server's outbound filter and the enforcement state reach a tenant who does not use the
API.

**Diagrams updated:** none (pages inside the existing client container).
