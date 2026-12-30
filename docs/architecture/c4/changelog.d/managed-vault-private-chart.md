## 2026-12-30: one-voter Managed Vault chart

**What changed:** An optional chart pairs an OpenBao StatefulSet and retained Raft claim with a private, mutually authenticated HAProxy listener on 9445. The listener admits only the typed client's routes. Bootstrap, seal and TLS files come from separate Secret mounts.

**Why:** Private setup and render tests can proceed before public routes, backup and custody are ready. No customer listener or product activation is added.

**Diagrams updated:** none. Updated the code view with the private listener and voter boundary.
