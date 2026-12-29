## 2026-12-29: rebuilding PostgreSQL indexes during a system image update

**What changed**
- DBaaS separates eligible indexes from blockers, and evaluates each one on some rows first. On confirmation it saves the definitions and enqueues a durable job in one primary transaction. The worker drops the indexes concurrently, repeats the check, changes the image and builds the indexes again.
- The worker waits for every instance to run the requested image. On the new image it clears old copies by name and object ID, then records the restore cutoff on the database clock before building. It accepts a matching valid index made by hand after that check.
- The job releases its hold after 30 minutes even if the image is late. The page names missing indexes without caching SQL. Project managers can copy definitions, request a retry or, once all instances agree, leave an index out.

**Why**
- An index built on an old primary can reach an upgraded replica through replication and silently hide rows. Searches without the index are slower but still return the right rows. A restore to a time before the last drop needs the old image for the same reason.

**Diagrams updated:** none (c3-components.md, row “DBaaS”).
