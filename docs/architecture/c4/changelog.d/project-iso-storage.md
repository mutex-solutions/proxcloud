## 2026-12-31: Project ISO storage and claim lifetime

**What changed:** The billing job reads confirmed project copies from `pveCustomerMedia`. Removal archives the meter in `cloudResourceHistory` in the same transaction that deletes the library row. The server job binds claims to its unique build name. Rescue attachment commits its claim and write intent together after prechecks.

**Why:** Quota includes staging and uncertain copies that must not be billed. The archive closes the final interval once. A reusable VM number cannot identify which claims a confirmed destroy should release.

**Diagrams updated:** C3 ISO server installation and billing resources tables.
