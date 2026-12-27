## 2026-12-27: project service accounts

**What changed:** `iam:manage` controls service accounts and their project tokens. The API checks the account and its project on every request. Resource events name the account and token ID, including when a server job finishes later. Project moves and deletions record credential changes in the same transaction.

**Why:** a job should not depend on a person's membership. A project move disables the accounts and revokes their tokens so the previous organization cannot keep using them.

**Diagrams updated:** c3-components.md (RBAC).
