## 2026-12-31: Mount extension images before a database machine is drained

**What changed:** the pull pod of stage 7 also mounts every image volume of the database pods on the old machine, one container per image. A container that could not be created does not count as a mount.

**Why:** PostgreSQL extensions are image volumes, not containers, so the drain began before they were on the new machine.

**Diagrams updated:** none. The components and their relations stay the same.
