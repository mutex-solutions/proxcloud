## 2026-12-30: bind application logins to current Vault ownership

**What changed:** App grants and revocations require journal admission. Portal activation and the audit outcome commit together. The native adapter binds session hashes to the current credential, project generation and exact KV item.

**Why:** A lost audit, suspension, transfer or reused secret name must not silently authorize a workload. Revocation blocks reads even if provider cleanup needs attention.

**Diagrams updated:** none. Updated the code view. Ingress and recovery evidence are independent release gates.
