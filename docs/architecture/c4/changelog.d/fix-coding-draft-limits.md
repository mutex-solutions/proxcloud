## 2026-12-31: Bound coding draft publication and claim the task at branch creation

**What changed:** Each API replica admits two drafts before borrowing sessions from the shared PostgreSQL lock pool. Under the per-task advisory lock, `githubapp` verifies and prepares immutable Git objects with a 64 MiB budget for distinct uploads. Before the first branch write, the project API rechecks the caller’s permissions, repository grant, task turn, state and change digest. It then commits the publication intent. Releasing a refused intent keeps the commit date for the same change and title.

**Why:** A timeout during preparation no longer locks a task, and either replica can recover the same branch after a refused pull request. Slow drafts cannot occupy the entire lock pool.

**Diagrams updated:** None.
