## 2026-12-27: DigitalOcean DNS for project certificates

**What changed**
- The portal lists domains and adds and removes TXT records through the DigitalOcean API.
  It checks the record by id before deletion. The token reaches every domain in the team.
  The portal uses it for certificates only. Tested against a fake API only.

**Why**
- Projects that use DigitalOcean DNS can renew certificates without moving their zones or adding a CNAME.

**Diagrams updated:** c1-context.md (external systems), c3-components.md (DNS tokens)
