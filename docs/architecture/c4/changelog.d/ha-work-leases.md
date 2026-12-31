## 2026-12-31: Stop provider changes when a shared lease ends

**What changed:** Proxmox and RustFS writers use renewable leases and pass cancellation to the provider. Customer and template uploads now share the provider lease and ISO check. Mail seeding takes a transaction lock after table creation. These operations no longer need a separate session pool. A new holder can retry unpublished default and worker groups and reserved buckets, and a project purge ends its reservations. Subnet grants and the CIDRs on the network row, which file share exports follow, are revoked before deletion is staged. The sync adds a CIDR to a row only from a list during which nobody held the SDN lease, and appliance cleanup rechecks the selected VM before destruction.

**Why:** A process mutex cannot exclude another replica, and a lost database session cannot stop an in-flight writer. The work context ends before the lease expires. Losing the seed transaction rolls back the check and insert together.

**Diagrams updated:** [Cross-replica critical sections](c4-code.md#cross-replica-critical-sections). No new components.
