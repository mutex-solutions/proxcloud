## 2026-12-31: scope Vault workload grants by resource and capability

**What changed:** The portal renders, installs and verifies the same fixed workload ACL. The native edge checks the current grant and its inventory binding on use. Removal still blocks sessions through the grant journal.

**Why:** Workloads can list a directory, update existing KV values or use one Transit key without gaining project-wide access. Exact-read grants retain their original policy.
