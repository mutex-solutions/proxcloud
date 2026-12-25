### Upgrade notes

- **Nothing to do with one sandbox provider.** At its first start the API writes on each sandbox API key, template and
  snapshot which sandbox provider it is on. Keys, templates and functions go on to work, also while an API replica of
  the older release still runs beside the new one, and after going back to it.
- **A request that names a service the project is not attached to** (`x-service-id` or `?serviceId=`) is now a `400`
  when it makes a sandbox API key or a function, and on every sandbox template route, the list too; these ignored it
  before. The lists of keys and functions still ignore it.
- **A project on several sandbox providers has to name one** (`x-service-id` or `?serviceId=`) when it makes a sandbox
  through the native API, an API key or a function; without it the answer is `400`. A provider that is switched off
  counts, so this is also so after you replaced one provider with another. The E2B API needs no change. Its older keys
  and templates are put on the first provider that is not switched off, which is where calls with them went.
- **Attach a second sandbox provider only when every API replica runs this release.** An older one ignores the field.
- **Going back to an older release on such a site mixes the locations up**: the older release takes the first provider
  that is on for every key, and finds the templates of all of them. Before you go back, delete the API keys and the
  templates of the second sandbox provider. To switch it off is not enough: its keys then start sandboxes on the
  first.

### Added

- **Sandbox API keys, custom templates, snapshots and functions stay in their location**
  (`internal/platform/project/sandbox_location.go`). A key works on the sandbox provider it was made on. While that
  one is switched off, a new sandbox answers `503` and nothing starts on another one. Templates are found, uploaded,
  built and deleted on their own provider only, and two providers can each have one of the same name. A template
  request of the console that names a sandbox service lists and finds only that one's; any other template is a `404`.
  The limits on templates and on builds at once count for each provider ([details](docs/managed-sandbox.md#51-keys)).
- `GET /api/v1/project/{id}/functions` and `GET /api/v1/project/{id}/sandbox-templates` take `?location=<id of a
  Proxmox service>`. Keys, templates and functions have `serviceId` in the answers. The MCP tools `create_sandbox` and
  `create_function` take `serviceId`.

### Fixed

- **Deleting a project with several sandbox providers removes on each one what is there.** The first one to be cleaned
  took the template records of the others with it, and their build pods and uploaded files stayed.
- **A request to wake a paused sandbox is checked against its own provider**, and no longer against the project's
  first. Resuming a managed sandbox stays unavailable: the answer is `403`, as before.
