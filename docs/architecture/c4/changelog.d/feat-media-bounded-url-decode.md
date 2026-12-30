## 2026-12-31: Decode compressed URL media within one staging reservation

**What changed:** The existing URL stage can stream a selected gzip or bzip2 response into the same private raw ISO file. It reserves the full per-ISO limit before reading a compressed body, bounds input and output independently, and verifies stream completion and optional packed and raw checksums before the normal copy journal.

**Why:** Publisher checksums can refer to the compressed download. Its declared size is not a safe upper bound for expanded bytes. Browser uploads remain raw; no provider or boot profile is enabled by this change.

**Diagrams updated:** none; the staging and provider boundaries are unchanged.
