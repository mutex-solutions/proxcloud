## 2026-12-31: Released addresses wait for their reverse name

**What changed:** A release of a public address (`PublicIPRepo.release`, and `ReleaseIfUnchanged` of the sync) asks the component
"Reverse names" whether a name may still stand in a zone of the portal. If so, the `pvePublicIp` row becomes a hold in the same
transaction: NIC `dns-hold`, no project. The job `reverseNames` removes it with the `dns_ptr` row. A hold is no allocation for the
meter, the quota, the orphan pass and the customer, and it is taken for every allocator, on each public network of the provider, and for the comparison of Proxmox providers.
An address of the internet that is allocated or held on one network of a provider is taken on all its public networks.
Removing the zone does not shorten the wait of a hold. A provider with holds is not deleted.
Without a zone of the portal nothing is held.

**Why:** The next customer of an address must not answer under the name of the one before. The row stays where every allocator, also
that of an older version, already looks.

**Diagrams updated:** c3-components.md (rows "Reverse names" and "Public IP pool"), c4-code.md
