## 2026-12-07: PR #788 the sandbox identity lists the pods of its own namespace in mode shared (no new element)

**What changed:** no component, container or route. Chart `proxcloud-sandbox` 0.2.3 (`templates/identities.yaml`, the
two shared goldens) renders in mode shared a Role `proxcloud-sandbox-prepull` in the release namespace
(`sandbox-system`) with one rule, `list` on `pods`, and its RoleBinding to the portal's identity
`sandbox-system/proxcloud-sandbox`. That identity's reach on a shared cluster grows by that one read: the specs and
states of the pods of `sandbox-system` (the prepull, node-setup, telemetry, sandbox-proxy; no secret is in them). No
`get`, no `watch`, no subresource, no write, no Secret, no other namespace. Mode separate renders what 0.2.2 rendered.
0.2.3 is not published, and the platform BOM still pins 0.2.2.

**Why:** image adoption (`project.AdoptSandboxImages`, `sandbox.TemplateAdoptions`) lists the prepull pods of
`sandbox-system` with the sandbox provider's kubeconfig. In mode shared the identity held pod reads only in the `sb-*`
and `fn-*` namespaces it bound itself, so the API server answered `403` at every run and no template of a platform
with placement `shared` followed a new image (found on a site at v0.14.2). The installer's identity and mode separate
hold the read cluster-wide. The DaemonSet's status, readable by name, was weighed and not taken: it does not say which
digest a node holds or which node is not Ready.

**Diagrams updated:** `c2-containers.md`, the sandbox chart row (0.2.3 not published yet). The C2 chart label still
names 0.2.2, the version the BOM pins.
