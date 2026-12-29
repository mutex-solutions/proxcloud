## 2026-12-29: Share three critical sections across API replicas

**What changed:** `pgdoc.DB.LockSection` takes a PostgreSQL advisory lock per Proxmox API address for worker firewalls, per RustFS admin endpoint for policy changes, and per database for mail template seeding. Lock errors are logged without stopping work.

**Why:** A process mutex cannot exclude another replica. RustFS bucket creation can change other projects' policies. A pool of its own with four connections lets a project attach take a policy lock while holding an ordinary advisory lock.

**Diagrams updated:** [Code-level lock scopes](c4-code.md#cross-replica-critical-sections). No component or trust boundary changes.
