### Added

- `/openapi.json` now gives the customer organization and organization-invitation routes their request and response
  shapes: organization CRUD, members and role changes, pending invitations, invitation links, and accepting or
  declining an invitation. The list routes also declare the `limit` and `offset` paging parameters. See #1045
  (`internal/server/openapi.json`).
