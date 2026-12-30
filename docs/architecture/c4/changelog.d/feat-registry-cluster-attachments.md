## 2026-12-30: Managed Kubernetes registry attachments

**What changed:** The project API stores same-project grants in `registry_attachments`, keyed by registry provider, Kubernetes provider and cluster external ID. The token exchange checks the grant on each request. Cluster deletion and project teardown remove the attachment.

**Why:** A project can grant pulls by namespace without distributing a long-lived Secret. Repair restores only the registry audience role and binding. The existing pull Secret API remains available.

**Diagrams updated:** None. The portal uses the existing Kamaji Application and tenant API for readiness and namespace discovery.
