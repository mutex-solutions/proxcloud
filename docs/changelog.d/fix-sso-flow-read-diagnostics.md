### Fixed

- **SSO reconcile logs distinguish an unreadable flow list from an incomplete one.** A successful read lists only the
  fixed, expected aliases that are missing; an unsuccessful read reports a failure category instead. Provider
  bindings and reconcile timing are unchanged (`internal/platform/sso/platform.go`, `internal/platform/sso/kcadmin.go`).
