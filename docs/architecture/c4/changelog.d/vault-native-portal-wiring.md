## 2026-12-30: Private portal listener for enrolled Vault edges

**What changed:** Portal pods may mount a dedicated native TLS identity and edge trust root. The chart renders a separate port 9446 Service and limits it to named edge `/32`s. The handler rejects alternate identities and dual-purpose client certificates.

**Why:** An operator can wire the portal end without sending Vault requests through the public API or broadening authority to other TLS clients.

**Diagrams updated:** none; updated the code view and operator chart documentation.
