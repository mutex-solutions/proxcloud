## 2026-12-31: Exact security group IDs for Proxmox server creates

**What changed:** A Proxmox `SERVER` create accepts optional `data.securityGroupIds`. The create plan resolves those
IDs against live firewall groups on the provider, requiring exact tenant group IDs that the project owns and that
are not Kubernetes worker groups. It refuses empty, null, malformed, repeated, missing or foreign IDs, and refuses
the field together with `securityGroupNames`; there is no display-name match and no default-group fallback. The
resolved IDs ride the existing create job plan. `ServerSecurityGroups` and `securityGroupNames` are unchanged.

**Why:** `ServerSecurityGroups` resolves a reference by name OR ID and stops at the first match, so a different
project-owned group with the same display name could win over the intended external ID.

**Diagrams updated:** None. `Service.ServerSecurityGroupIDs` is a new method beside `ServerSecurityGroups` in the
existing firewall service; no container, trust boundary or network edge changed.
