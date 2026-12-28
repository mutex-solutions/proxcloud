## 2026-12-28: registry identity on hosted Kubernetes workers

**What changed**
- Worker bootstrap installs a kubelet credential provider for the site's registry hosts. The tenant resource set grants node identities permission to request pod-bound tokens for the registry audience only. The provider checks the registry before returning credentials, and distinguishes a denial from an outage.

**Why**
- Kubernetes can pull by pod identity without keeping a reusable registry login on a node. A registry outage does not by itself block reuse of an image already pulled by that identity.

**Diagrams updated:** none.
