## 2026-12-25: sandbox keys and templates name their sandbox provider

**What changed**
- Components "E2B-compatible API" and "Custom templates": rows of `sandbox_api_keys` and `sandbox_templates` carry
  `serviceId`. The API key decides on which sandbox provider a call runs; before, each call took the project's first
  provider that was not `DISABLED`. Uploads, builds, the job `sandboxBuildSync`, the wake of a paused sandbox and the
  teardown of a project use the provider of the record (`internal/platform/project/sandbox_location.go`).
- Component "Project provisioning": `BootstrapOnto` writes the field into the older rows of a project before it attaches
  the project to a further sandbox provider, and refuses the attach when that fails. The API does the same at its start,
  and the job every minute.
- A create of a sandbox, a key or a function on a project with several sandbox providers has to name one.

**Why**
- With sandboxes in two locations, switching the first off moved every key to the second without a word, and the first
  provider whose teardown ran deleted the template records of all of them.
- On a project with one sandbox provider a row without the field is read as before, because an API replica of the release
  before it still writes such rows, and drops the field from a template it saves, while an upgrade is rolled out. With
  several providers whoever is about to use such a row writes the field first: read as before, it would be every
  provider's, and a teardown of one would delete it.

**Diagrams updated:** none; `c3-components.md` (rows "E2B-compatible API" and "Custom templates").
