### Added

- **Functions: `sandbox-proxy` can keep function hosts to a list of source ranges** (#PRNUM,
  `internal/sandboxproxy/fn.go`, `cmd/sandbox-proxy/main.go`, `docs/managed-functions.md`). `FUNCTION_INTERNAL_SOURCES`
  (CIDR ranges separated by commas, read at start) serves a function host only to a caller whose address is inside
  them; any other caller gets the answer of a host nobody has, and nothing is looked up or woken. The address is the
  peer's (the Service keeps it with `externalTrafficPolicy: Local`), never a forwarded header. Empty, the default,
  serves every caller as before, so an upgrade changes nothing; a list that does not parse turns function hosts off.
  Sandbox hosts are not affected. The sandbox chart does not set it yet.
