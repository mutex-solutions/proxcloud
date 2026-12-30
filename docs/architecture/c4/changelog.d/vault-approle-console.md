## 2026-12-30: customer Vault AppRole management

**What changed:** The customer console lists application login metadata through the scoped project API. Creation requires a ready admin/read overview, an explicit `canCreateApp` list decision for that target, selection from existing KV paths and confirmation. It rechecks the list before issuing one POST. Revocation uses the listed login ID and does not require creation eligibility.

**Why:** An attached Vault and an administrator role do not prove that native workload access or credential issuance is safe. One-time credentials use the uncached Vault transport and temporary panel state, never the login list, router or persistent storage. Scope changes abort reads and discard late responses; they cannot undo an accepted mutation.

**Diagrams updated:** none. No new service boundary or browser connection to OpenBao.
