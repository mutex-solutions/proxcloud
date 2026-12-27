## 2026-12-28: platform chart pins for object storage, the registry and sandboxes

**What changed**
- The platform BOM pins services gateway 0.5.1, registry 0.2.0 and sandbox 0.3.0. The gateway pods roll, the registry pod restarts and each sandbox machine gets the new gVisor package. The build namespace and permissions stay off.

**Why**
- AWS SDK reads get a second try. The registry front reports tag activity and serves template repositories. Both services can use an existing issuer. Running sandboxes keep their runtime until they end.

**Diagrams updated:** none. The connections stay the same. Updated the chart descriptions in `c2-containers.md` and the registry front in `c3-components.md`.
