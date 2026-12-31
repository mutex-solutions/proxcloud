## 2026-12-31: Operator roles decide what an operator may do

**What changed**
- Admin component: the operator gate reads the caller's `adminPermission` row and resolves its role, built-in or
  custom, on every request. An account of the operator realm without a row holds every permission; a revoke keeps the
  row with the role `REVOKED`, which holds none.
- Job triggers: each one asks the same gate for the permission of its job.
- Audit: the actor of an operator event carries the role.

**Why**
- The gate gave every account of the operator realm every permission, so the roles an owner had given had no effect.

**Diagrams updated:** none; no component or relation is new.
