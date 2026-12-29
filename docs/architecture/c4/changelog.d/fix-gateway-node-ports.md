## 2026-12-29: A project's gateway answers DNS, DHCP and ping only

**What changed**
- The project's `IN ACCEPT` in the cluster firewall (`projectIsolationRules`) is now three: UDP 53 and 67, TCP 53, and ICMP. The `FORWARD ACCEPT` between the project's subnets and the provider-wide DROPs stay as they were.
- `setProjectIsolation` adds the new rules before it removes one it replaces, unless that one names a subnet the project no longer has.
- A project with a subnet outside the current `cidrPool` gets two `IN DROP`s of its own (`retainedGatewayDrops`): the provider-wide DROP names the current pool only.

**Why**
- A gateway address in a simple zone is an address of the Proxmox node. The former rule accepted every port there, which includes ssh and the Proxmox API.
- The sync rolls the rules out to projects that are in use. Their DNS and DHCP keep an ACCEPT at every step as long as the provider-wide DROPs do not change in the same sync; a change of those rebuilds the list as before.

**Diagrams updated:** none; the text of `c4-code.md` (C4.1) names the rules.
