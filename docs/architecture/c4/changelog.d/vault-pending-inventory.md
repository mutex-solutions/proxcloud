## 2026-12-31: recover managed Vault quota reservations

The private portal stamps new KV paths with the reserved item ID using the scoped provisioner and records the provider's original creation time. Requests and a non-billing maintenance job reconcile pending quota slots under the existing project and site fences. Tenant credentials cannot update KV metadata. Missing or mismatched evidence does not trigger a retry of the original mutation.
