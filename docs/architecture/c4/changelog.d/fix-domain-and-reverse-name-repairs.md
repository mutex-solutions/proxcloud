## 2026-12-31: A failed read withdraws no function domain, and provider changes do not wait for zone checks

**What changed:**

- The minute's pass over custom domains publishes a whole snapshot or none. A failed database read ends the pass and leaves the Secret on the sandbox cluster as it is; only a clear no leaves a domain out. The sync of the public marks leaves a function alone in the same case.
- Whether a reverse name is the portal's or the address provider's work follows from the delegation in the public answer alone. Whether every name server has the record is not part of that. Resolvers that differ in the pointers alone still say where the records stand, and when they give no clear answer at all, a zone that its own check found live counts as the portal's. A clear answer about one address goes before the state of its block.
- The platform runner forgets the built public edge together with the sandbox provider that held it. Where an earlier release kept the edge alone, Remove and edge changes go on once no provider row of the installation holds an edge.
- Deletes of Proxmox and PowerDNS providers, saves of PowerDNS providers and changes of a Proxmox provider's network settings try the `dns-reverse-zones` lock and refuse when it is taken. They held the lock of all Proxmox providers while they waited. A delete compares the kind of the provider again under the row lock.

**Why:** A zone check may take more than a minute, and a lost database connection says nothing about a domain.

**Diagrams updated:** none.
