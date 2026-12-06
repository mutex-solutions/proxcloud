### Fixed

- **API: a path no route serves answers 404 without a credential too** (#744, refs #721, `pkg/auth/auth.go`,
  `docs/auth.md`, `docs/api.md`). Without a valid credential, every path outside the public list answered `401`
  with `WWW-Authenticate: Bearer`, also a path the API has no route for, which answered `404` once a credential was
  sent. An MCP client that probes `/.well-known/oauth-authorization-server`, `/.well-known/openid-configuration`,
  `/register` or `/sse` on the API host read that `401` as a sign-in request or a failure and spent a round trip on
  each. Such a path now answers `404` with the `not_found` envelope, with or without a credential, and no handler
  runs for it. A path a route serves, under any method, still answers `401` without a credential: the walk of every
  route of the router in `TestNoCredentialProtectedRoutesAnd404` holds this.
