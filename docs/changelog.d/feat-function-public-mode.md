### Added

- **Functions: `sandbox-proxy` has a public mode for function hosts, which nothing runs yet** (#769,
  `internal/sandboxproxy/fn_public.go`, `internal/sandboxproxy/fn.go`, `cmd/sandbox-proxy/main.go`,
  `docs/managed-functions.md`). Started with
  `FUNCTION_PUBLIC_DOMAIN` (the public zone), the proxy serves only the functions whose Deployment carries the public
  mark, from one list read at most every 2 s (`502` while it cannot be read again), by the `Host` header alone. It
  checks the host, the mark, the `Proxcloud-Function-Token` (against the hash on the Deployment, in constant time;
  the header never reaches the instance) and the function's rate limit (never above the provider's; failed tokens
  take from a bucket of their own) before it wakes, reports or counts anything, and talks to the portal with
  `PROXCLOUD_FUNCTION_PUBLIC_WAKE_TOKEN`. Limits: a 32 MiB body (`413`), 10 s for the headers of an HTTP/1 request,
  60 s for an instance to start its answer (`504`), 120 s idle, 1000 connections per replica; a served request ends
  within about 5 s of the mark going. A setting of the private proxy, or no certificate, wake URL or token, ends
  the process at start. No chart runs it yet, and public endpoints are not offered in this release; the private
  proxy is unchanged, except that a report the portal refuses with `403` is sent again in halves without the
  functions it refuses.
