## 2026-12-25: a front for the platform's container registry that holds quotas

**What changed**
- New component "Container registry, front": `internal/registryfront`, started as `sandbox-proxy registry-front`. It runs in the
  pod of the registry (Zot), which is reached through it alone.
- New trust boundary: a registry client to the front. The front takes nothing but a pass the portal signed (Ed25519, 5
  minutes, for this registry), and hands a login on to the portal's token service without judging it.
- New relation, the front's side only: the front to the portal, `GET /api/v1/internal/registry/token`.
- The registry's chart runs the front, and no other mode of `sandbox-proxy` changed.

**Why**
- Zot looks at a size limit when an upload is finished. Unfinished uploads take space at once and stay for an hour, so one
  project could fill the volume of all.
- Several of Zot's advisories concern who may read what with a pass. The front decides that a second time, from the path and
  the pass alone.
- It is a mode of `sandbox-proxy` because that image is built, scanned and signed already.

**Diagrams updated:** c3-components.md, row "Container registry, front". The container is drawn in c2-containers.md, section C2e.
