### Added

- Object storage, file shares, the container registry, sandboxes and functions follow the project location switch.
  Empty lists link to locations with resources. When two providers serve the same location, you can choose between them.
- The registry and sandbox key lists accept `location`. Registry tokens made with `x-service-id` work only with that
  registry. Existing project-wide tokens keep working (`internal/platform/project/registry_tokens.go`).
- A Kubernetes namespace can pull from several registries. Renewing one login keeps the others in place.
