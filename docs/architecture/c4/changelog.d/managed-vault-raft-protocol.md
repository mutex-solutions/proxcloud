## 2026-12-30: private Vault snapshot transport

**What changed:** The private edge and client admit a bounded Raft snapshot GET and a known-length restore POST on one exact root path. The client rejects transport truncation, redirects and partial consumption.

**Why:** An incomplete stream must not count as a usable backup. A failed restore must never fall through to a forced restore or a blind retry.

**Diagrams updated:** none. Updated the private client code view.
