## 2026-12-31: Keep legacy scoped Vault plans billable

Vault tariff selection checks current scoped membership separately from its start clock. Unknown legacy starts stay in the tariff digest as zero clocks; matching observations still have to prove each completed hour. A plan reassignment or reactivation changes the digest and breaks that continuity. No backfill or data migration is needed.
