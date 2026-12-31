## 2026-12-31: Managed Vault returns ESO manifests at enrolment

**What changed:** The Kubernetes login creation response includes two namespaced ESO manifests. The portal takes the host from the verified site and the account, path, Vault namespace, role and audience from the enrolled login. The caller selects field names only.

**Why:** The customer can apply the manifests without handling a credential or granting the portal write access to the cluster. ESO uses the existing workload endpoint and exact-path policy. The customer remains responsible for the copied Secret.

**Diagrams updated:** none. Updated the code view.
