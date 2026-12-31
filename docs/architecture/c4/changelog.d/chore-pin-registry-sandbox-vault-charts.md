## 2026-12-31: Vault in the platform BOM, newer registry and sandbox charts

**What changed**
- The platform BOM pins registry chart 0.3.0 and sandbox chart 0.3.2, and has the new optional component `vault` (chart 0.5.0), rendered only with `spec.vault`.

**Why**
- Registry mirrors, function builds and a Vault each need a chart that the BOM did not pin, so no site could use them.

**Diagrams updated:** none. The connections stay the same. Updated the chart descriptions in `c2-containers.md`.
