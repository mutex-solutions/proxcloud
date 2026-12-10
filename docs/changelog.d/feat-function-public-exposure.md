### Added

- **Functions: the portal's side of public endpoints, not offered yet** (#733,
  `internal/platform/project/cloud_function_public.go`,
  `cloud_function{,_deploy,_scale,_proxies}.go`, `internal/cloud/function`, `internal/cloud/sandbox/config.go`,
  `internal/platform/admin`, `internal/platform/mcp/tools_client.go`). A function takes `exposure` (`private` or
  `public`), `auth` (`token` or `none`) and `publicRateLimit` (`{rps, burst}`, lower than the provider's only).
  The operator offers public endpoints per sandbox provider with `config.sandbox.functions.public`
  `{enabled, allowedProjects, rateLimit}`: project ids one by one, no entry for every project. Asked for where the
  block is off or does not name the project, a public endpoint is still `400` "not offered". The function's
  Deployment carries the mark (label `proxcloud.io/function-exposure=public`, annotations
  `proxcloud.io/function-rate-limit` and `proxcloud.io/function-auth-sha256`, written by one patch; the same label
  on the pod template, which the function's own rolling update carries) only while the project is allowed, the
  function is not suspended and its project can be billed; the member's update, a suspend, the provider's save and
  the deploy sync strip it. `POST /api/v1/project/{id}/functions/{fn}/token` mints a caller token (32 random
  bytes, kept as its SHA-256, shown once). The proxy routes take the public proxy's own token
  (`secret.functionPublicWakeToken`, stored by a platform run only) for those functions alone, and keep its reports
  apart from the private proxy's records. Audit verbs
  `SET_EXPOSURE` and `SET_TOKEN`. Public endpoints are not offered in this release: the provider's block is off by
  default and no console form switches it on, so a request for one answers `400` "not offered". The public proxy, its
  chart and the platform settings come later: until then a function is served on no public address.

### Changed

- **Functions: a host label is never issued again, under any domain** (#733,
  `internal/platform/project/cloud_function.go`). `function_hosts` keeps the first label of every host ever issued
  and its date, nothing else; the records of an earlier release (the whole host, its function and project) are
  turned into that at start. A create whose draw gives a released label draws again, also when the provider's
  domain changed since.
