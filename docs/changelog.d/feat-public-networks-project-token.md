### Added

- **A project token can list the project's public networks.** `GET /api/v1/project/{id}/public-networks` now answers
  a token of any level, `read` included, so a script can find the network to attach a server to without a person's
  session. Before, a token got `404`. People who are signed in see the list as before. The API level is now 3
  (`internal/platform/project/publicnetworks.go`, `pkg/auth/projecttoken.go`).
