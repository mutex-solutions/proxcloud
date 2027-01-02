## 2026-12-31: Keep the public address of a server across a rollback and a repeated restore

**What changed:** A rollback writes the server's network cards, addresses and seed CD from before it back to the VM before the start. The `startAgain` record on the server's row carries them, so that the sync can finish an interrupted rollback of a server that ran, with the UUID of the VM they are for. A later attach or detach takes them out. Every restore compares the restored addresses with the allocations before the start: a public card whose address is not the server's goes, and a private address of another server keeps the server stopped. The services sync makes the same check when it settles a restore, under the server's admission. It claims a public address only while the ip filter of the card allows it, and none for a server whose restore is not settled. A seed CD that a restore brought back is known by the seed journal and can be replaced.

**Why:** Snapshots and backups hold the address of their own time, which can be allocated to another server by now.

**Diagrams updated:** none.
