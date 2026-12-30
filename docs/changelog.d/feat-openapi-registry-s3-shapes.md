### Added

- `/openapi.json` now gives the project container-registry and S3 routes their request and response shapes: registry
  status, repositories, tag deletion, mirrors, cluster pull access, registry tokens, S3 credentials and extra S3 keys.
  The operation descriptions name the required project permissions, selection headers and query parameters, and the
  mirrored status and error responses. See #1045 (`internal/server/openapi.json`).
