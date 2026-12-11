### Upgrade notes

- **Admin API: an unknown path or method answers `{"error": …}`, not `{"errors": …}`** (#905, refs #889,
  `internal/platform/adminapi/adminapi.go`). A client that read `errors.code` (`404`, `405`) on such an answer reads
  `error.code` (`NOT_FOUND`, `METHOD_NOT_ALLOWED`) now, as on every other Admin API error.

### Fixed

- **Admin API: a path or method it does not serve answers in its own error shape** (#905, refs #889,
  `internal/platform/adminapi/adminapi.go`, `pkg/auth/auth.go`, `docs/api.md`, `docs/auth.md`, `docs/architecture.md`,
  `docs/architecture/c4/c3-components.md`, `web/admin/src/docs/content/reference/overview.md`). Under `/admin-api/v1`, a
  path no endpoint has answered `404 {"errors":{"code":404,"message":"not_found"}}` and a method its path does not have
  answered `405 {"errors":{"code":405,"message":"method_not_allowed"}}`, the customer API's shape, while the reference
  says every Admin API error is `{"error":{"code","message"}}`. They now answer `404
  {"error":{"code":"NOT_FOUND","message":"Not Found"}}` and `405 {"error":{"code":"METHOD_NOT_ALLOWED","message":"Method
  Not Allowed"}}` with an `Allow` header naming the path's methods, for every method the router knows (`GET`, `HEAD`,
  `POST`, `PUT`, `PATCH`, `DELETE`, `TRACE`, `CONNECT`, `QUERY`); any other method (one in lower case, say) still gets
  the customer API's `405`, as before. The reference's error table lists the `405`, and the `502 BAD_GATEWAY` of the
  user create and delete it lacked. The order with authentication is as before: an unknown path answers `404` with or
  without a signature, a known path under another method asks for one (`401`). Paths outside `/admin-api/v1` answer as
  before, `/admin-api/users` too. `TestUnknownRouteAnswersTheErrorEnvelope`,
  `TestMethodNotAllowedNamesTheRouteTablesMethods` and `TestAdminAPIUnknownRouteAnswersItsEnvelope` (job `go-test`) hold
  it. Not verified on a lab.
