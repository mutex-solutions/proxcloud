## 2026-12-29: rebuilding PostgreSQL indexes during a system image update

**What changed**
- DBaaS separates eligible indexes from blockers, and evaluates each one on some rows first. On confirmation it saves the definitions and enqueues a durable job in one primary transaction. The worker drops the indexes concurrently, repeats the check, changes the image and builds the indexes again.
- The job notes for each index the running image it built it on (the primary's image id, the server's build and its collation versions). It ends only when every index was built on the image the Application asks for. A refusal or a change that is taken back ends on the old image. A late image gets the indexes a second time.
- The database row reports missing indexes without storing SQL in the resource cache. Project managers can fetch the definitions, request a retry or leave an index out. A restore, a major upgrade and another image update wait only for the image part, not for a missing index.

**Why**
- A normal index can be absent while the database serves requests, but one with the order of another image gives wrong answers without an error. Tying each index to the image it was built on keeps such an index out whatever the rollout does. Saving the definition before the drop lets the portal resume after a restart.

**Diagrams updated:** none (c3-components.md, row “DBaaS”).
