## 2026-12-31: Kubernetes accounts log in to Vault through the portal

**What changed:** The workload edge and the portal's native listener accept a ninth request, the Kubernetes login. The portal finds the grant by its ID, lets the enrolled cluster review the account token and opens the session at Vault with a SecretID for one use that it makes itself. The session, its audit and its reads are those of an AppRole login.

**Why:** Vault needs no Kubernetes auth mount, no way to tenant APIs and no reviewer credential. The grants of both kinds keep one policy shape, one session table and one revocation. The review runs before the regional lock, so a slow cluster holds up only its own project.

**Diagrams updated:** none; the portal already reaches the API of managed clusters. Updated the code view.
