## 2026-12-30: scope Vault AppRoles to a single KV leaf

**What changed:** The namespace client creates and reads back a generated role and ACL, checks SecretID metadata, verifies five-minute session grants and revokes by accessor. Private edge rules restrict methods and generated names.

**Why:** An app must not inherit project-wide permissions, see sibling paths or renew indefinitely.

**Diagrams updated:** none. Updated the code view. No public listener added.
