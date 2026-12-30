## 2026-12-30: project registry mirrors

**What changed**
- The portal stores project and registry scoped mirrors in `registry_mirrors`. A separate `registry-mirror` process receives tag resolutions from the front and requests a job over HTTPS with a dedicated key. Only that process opens connections to upstream registries.
- The portal opens the sealed login for the job and signs a short-lived pass for one repository. The worker streams the selected linux/amd64 blobs and publishes the unchanged manifest last through the ordinary front. Digest reads go directly to the local registry.
- Login checks use a short-lived sealed candidate in `registry_mirror_checks`. The worker receives no write pass for a check. Removal stops issuing passes, then the usage poll removes cached tags after existing passes drain. The life cycle planner and daily run recheck mirror state separately.

**Why**
- The worker needs neither the registry volume nor the signing key. The front keeps its existing project boundary, quota and usage accounting. A failed upstream refresh need not interrupt a cached pull.

**Diagrams updated:** none.
