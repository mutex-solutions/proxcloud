## 2026-12-30: Check one portal primary's pool budget

**What changed:** The three-host preview sets an explicit API pool limit and checks the proposed API rollout, lock pools and bundled issuer against one CNPG primary's connection limit at render time.

**Why:** Standbys do not increase available writer slots. A site's extra environment list can replace values from the preview, including connection settings.

**Diagrams updated:** none. The existing database clients and endpoints are unchanged.
