## 2026-12-07: PR #751 a load balancer's appliance takes no DHCP (no new element)

**What changed**
- VM firewall (C4.2, `internal/cloud/pve/firewallsvc.go`, `SecureVM`): behaviour change. A VM with a tag
  `pc-lb-<id>` gets the options `applianceFirewallOptions` (`dhcp=0`) and no `0.0.0.0` in its ip filter sets; every
  other VM keeps `vmFirewallOptions` (`dhcp=1`). Rows `vmFirewallOptions` and the address paragraph of c4-code.md.
- No container, component or relation is added or removed.

**Why**
- Both NICs of an appliance have fixed addresses (a tenant network with DHCP is refused for a load balancer), so the
  DHCP option of the VM firewall had no use on it.

**Diagrams updated:** none (c4-code.md, C4.2 table and address paragraph).
