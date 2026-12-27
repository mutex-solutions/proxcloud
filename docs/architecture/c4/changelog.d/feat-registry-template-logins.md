## 2026-12-27: reserve sandbox template paths in the registry token service

**What changed**
- `TemplateRepo` checks `t/<project>/<20 lowercase hex digits>`. Only a project's sandbox login or a build login for that exact repository can request a pull. The registry must name the installation's sandbox provider in `config.registry.templateSandboxId`, and the project must have both services. No platform run sets this field yet.

**Why**
- Customer paths start with the project, but template paths start with `t`. The token service refuses every push there while the registry front counts storage by the first path part.

**Diagrams updated:** c3-components.md (container registry, token service).
