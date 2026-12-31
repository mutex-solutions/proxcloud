## 2026-12-30: Managed Vault Kubernetes workload reference (offline)

**What changed:** A fixture-backed binding check requires the exact project and linked providers, immutable cluster, namespace and ServiceAccount identities, Vault namespace generation, and active KV item. Its output is a namespaced ESO `SecretStore` and single-field `ExternalSecret` reference. No runtime component, route, network permission or credential changed.

**Trust boundary:** The offline check is separate from enrolment and authentication. The example cannot authorize a workload or revoke a Secret already copied by ESO.
