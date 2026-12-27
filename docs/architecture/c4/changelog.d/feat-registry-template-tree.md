## 2026-12-27: serve sandbox templates through the project registry

**What changed**
- The registry front checks the `t/<project>/<template>` grammar, the project's identity, and the login's kind and scope. Build attempts can write only their assigned tag. The front checks the current digest under the repository lock and refuses a different digest.
- The storage walk includes `t/<project>/` in the existing project total. The portal's `/usage` response breaks out template bytes by project and template id. Platform runs do not enable template logins yet.

**Why**
- Templates share the registry volume and quota without letting a customer login read or replace them.

**Diagrams updated:** c3-components.md (container registry, token service and front).
