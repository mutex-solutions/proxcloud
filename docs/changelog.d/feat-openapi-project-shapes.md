### Added

- `/openapi.json` now gives the customer project CRUD and project-membership routes their request and response shapes:
  project create, list, read, rename, move to another organization, scheduled deletion, immediate deletion and deletion
  cancel, plus member list, add, role change and removal. The list routes also declare the `limit` and `offset` paging
  parameters, member removal declares its `sub` query parameter, and scheduled deletion declares `cascade`. See #1045
  (`internal/server/openapi.json`).
