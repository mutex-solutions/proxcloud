## 2026-12-31: Connection requests that change nothing take no network lock

**What changed:** `requestPeering` asks `peering.Repo.Standing` before it takes the `sdn-apply` lock. The row that stays, or a limit that refuses a new one, is the answer, without a call to Proxmox. Where the caller accepts, at once or later, the live limit of the receiving network is checked before the lock too; a blind request does not reveal it. `Request` and `Activate` decide again in their transaction, and activation stays under the lock. The exchange limit of a workload rule counts per rule and address, and the PowerDNS client follows no redirect. For a provider with managed reverse zones, a saved address that redirects counts as unavailable when the final one is entered: ownership, SOA and the published PTR records are checked there.

**Why:** all locations share the lock, and it was held through live firewall checks. Anybody who knew the audience of a rule could use up its limit. A redirect took the PowerDNS key to another server.

**Diagrams updated:** none.
