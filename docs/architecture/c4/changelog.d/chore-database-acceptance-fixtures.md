## 2026-12-31: Cover database storage warnings and billing with offline fixtures

**What changed:** A simulated PostgreSQL replica reports a lost slot with backups and a disk-full risk without them. A separate MySQL fixture verifies that three 20 GiB volumes against a 40 GiB target report a 60 GiB shortfall while the existing billing projection still uses the configured 120 GiB. The fixture does not change charges or apply credits.

**Why:** These tests cover portal behavior, not the underlying storage. Verify primary writes and retained WAL on a live database (refs #1314), and compare actual PVC expansion with the stored and billed size (refs #1319).

**Diagrams updated:** none.
