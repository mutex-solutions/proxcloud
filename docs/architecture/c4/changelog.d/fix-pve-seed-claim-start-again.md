## 2026-12-31: Short seed claims, and servers started again after an interrupted action

**What changed:** Backup, restore and a journaled server delete no longer hold the provider's seed lock and claim while they run. A backup and a restore take the lock only for the recovery pin, a delete only to release the server's seed. The server's admission keeps these actions apart on one server. The sync ends a claim that nobody holds, that is older than 15 minutes and that has no write with an unknown end. A restore, a rollback and a resize record on the server's row (`startAgain`) that it ran before they stop it. The services sync starts such a server after it settled the restore, and any accepted power action ends the record.

**Why:** One long action stopped the creates and deletes of every customer on the provider. A process that died during it left the claim for an operator, and a server that ran before stayed off.

**Diagrams updated:** none.
