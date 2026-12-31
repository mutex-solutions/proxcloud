## 2026-12-31: Enroll and renew the native Vault edge

**What changed:** Under the installation and site locks, the operator action checkpoints the portal-created TLS Secret UID and leaf pin. After Argo CD syncs the installed chart, the lifecycle owner checks the namespace, proxy config, network policy, Service and Deployment before recording their identities and the admitted template hash.

**Why:** Argo CD creates the stateless edge objects, not the portal. A run renders the edge only once its Secret is recorded; otherwise the Vault wave would wait for a Deployment that cannot start. Verified reads of those objects can complete enrollment without treating a Secret found by name as trusted. Rotation uses a new immutable bundle and retires the prior pin without deleting the old Secret.
