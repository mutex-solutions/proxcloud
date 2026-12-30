### Added

- `/openapi.json` now gives the remaining generic customer tags their request and response shapes: `user`, `init`,
  `auth`, `console`, `download`, `events`, `features`, `flavor-categories`, `groups`, `kyc`, `nocloud`,
  `platform-configuration` and `search`. Public token/bootstrap routes keep `security: []`, protected routes inherit
  bearer authentication, and paging, error statuses, binary/SSE responses and credential-free schemas are declared.
  See #1045 (`internal/server/openapi.json`).
