## 2026-12-31: Raft claim capacity preflight

**What changed:** The create-only Raft claim step refuses, under the installation lock and before the PVC POST, when any candidate system node's boot store cannot hold the whole claim with the 15% reserve kept free. The read uses the installation's own already loaded stored CAPI credential; a shared or non-local boot store (the managed boot-store type allowlist, not the Shared flag alone), an empty candidate set or unreadable evidence refuses the claim. Provider errors stay out of the answer.

**Why:** The create step is not retryable by discovery and a Pending claim is not an allocated disk; a candidate without room would strand the claim, one node's free space never stands in for another's, and a clustered or network backend reports room that no single node owns.

**Diagrams updated:** none (read-only measurement of candidate free space; no new route, client or write).