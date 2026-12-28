### Added

- **Clients can check what the API supports.** Every answer to an authenticated caller carries `X-Proxcloud-Api-Level`,
  a whole number that goes up by one with each change a client can depend on and never goes down. This release starts
  at level 1. A script or an infrastructure-as-code tool can read it on its first call and stop before it writes to a
  site that is too old. Anonymous callers and refused credentials do not get the header. `docs/api.md` lists the
  levels (`internal/server/server.go`, `internal/server/openapi.json`).
