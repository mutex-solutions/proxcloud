## 2026-12-31: A project deletion waits for uploads only where one can arrive

**What changed:** Before the portal gives a right to push into a project's repositories (the token service for logins and builds, the mirror worker's pass, and the portal's own tags on images that deployments and imports need), it records in the project's row until when such a push can still end (`registryPushesUntil`). It reads the project under its row lock, so a deletion that began gets no new right and a later one finds the record, whichever API replica wrote it. One write covers a minute of pushes, and a pull writes nothing. The deletion waits until the recorded time instead of 26 minutes after the project left `ENABLED`. A project without a record waits as before, unless it never had a login that can push, a build, a mirror or a repository. That is decided before the teardown takes the logins away, and is kept in the same field. The project's answers say what the deletion waits for.

**Why:** Every deletion waited for a push that could not exist, also in projects that never used the registry.

**Diagrams updated:** none. The same components talk to each other.
