## 2026-12-29: a node template can be built again

**What changed:** `k8s-node-templates.yml` has the input `rebuild`. The builder renames the template of the same version and takes its node template tags off before it builds, and waits until the cluster's list shows it.

**Why:** The package key inside the published node images expired on 2026-12-29. The same Kubernetes versions are built again with the renewed key.

**Diagrams updated:** None.
