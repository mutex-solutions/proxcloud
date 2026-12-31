## 2026-12-31: Kubernetes account tokens for Vault are reviewed by the portal

**What changed:** The portal sends a presented service account token to the API of the managed cluster it was enrolled for (`TokenReview`), with the kubeconfig it already holds for that cluster, and compares cluster, namespace and account UIDs with the recorded ones. No login route calls it yet.

**Why:** Managed clusters can share an issuer, so the issuer is no proof of the cluster. A check by the cluster itself also notices a deleted account at once, and Vault needs no way to tenant APIs and no reviewer credential of its own.

**Diagrams updated:** none; the portal already reaches the API of managed clusters.
