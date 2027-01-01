### Added

- Coding tasks have an API: `/api/v1/project/{id}/coding` stores model keys, starts a task on a connected repository, takes further messages, and stops and deletes tasks. It is off until the operator sets `PROXCLOUD_CODING_PROJECTS` (Compose: `CODING_PROJECTS`) to project IDs or `*`. A customer needs an API key of the model vendor; sign-in tokens are refused.
