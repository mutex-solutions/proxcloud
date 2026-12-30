### Added

- `/openapi.json` now gives the remaining customer organization and project-invitation routes their request and
  response shapes: organization audit list and CSV/JSON export, custom role CRUD and permission metadata, organization
  SSO configuration, tests and domain claims, plus project invitation create, list, lookup, revoke, accept and decline.
  Cursor and offset pagination parameters, the 202 invitation responses and the relevant error statuses are declared.
  See #1045 (`internal/server/openapi.json`).
