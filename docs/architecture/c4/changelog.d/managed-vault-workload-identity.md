## 2026-12-30: Bind Vault maintenance to the recorded workload

**What changed:** The private maintenance client checks the recorded Kubernetes namespace, Raft claim, PV, CSI handle and immutable seal Secret. The edge admits a token-free mTLS health read for the pinned OpenBao version and cluster ID. A disabled provider preview carries an installation reference, never service credentials.

**Why:** A replacement object of the same name must not receive maintenance traffic or become a provider. Neither a healthy cluster nor a saved provider reference proves custody or a successful backup.

**Diagrams updated:** none; updated the lifecycle code view.
