### Added

- `/openapi.json` now gives the customer project runner-pool, function, sandbox API key, paused sandbox,
  sandbox-template and service-account sandbox-key routes, plus the GitHub App link and callback routes, their request
  and response shapes. Runner/text responses declare their result schemas, the empty 202 responses of function deletion
  and pending runner-pool operations and the empty 204 paused-sandbox deletion are documented, and each operation states
  its effective authentication, including the project-token level or refusal. See #1045
  (`internal/server/openapi.json`).
