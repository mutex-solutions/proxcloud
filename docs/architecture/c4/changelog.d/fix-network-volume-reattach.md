## 2026-12-31: Preserve reverse names and check snapshot quota on reattachment

**What changed:** Reattaching a public network preserves the allocation date when the address names the server row. For older allocations without a row ID, `PublicIPRepo.resume` and `reversedns.Service.Redate` update the allocation and its matching `dns_ptr` row in one transaction. A volume attach uses `holdPVEQuotaIncrease` without the provider growth check.

**Why:** A late release for a reused VM number must not take the address. Raising the reverse name's revision keeps a concurrent DNS pass from mistaking the new date for a release. Attaching an existing volume increases the quota charge for snapshots without allocating storage.

**Diagrams updated:** None. Updated the public IP pool and quota tables in `c3-components.md` and `c4-code.md`.
