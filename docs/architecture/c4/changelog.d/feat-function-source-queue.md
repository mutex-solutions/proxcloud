## 2026-12-30: Function sources and GitHub polling

**What changed:** The project API records a source separately from the serving snapshot. The scheduled poller checks the builds grant, reads a branch outside the transaction, then locks the function to enqueue a frozen commit. Reconnecting changes source revisions and supersedes stale work in the grant transaction.

**Why:** A selection must not enable polling by itself. Delayed GitHub responses must never override a later source choice or rollback.

**Diagrams updated:** none. See the function source and queue row in `c3-components.md`.
