### Fixed

- **A refused MCP credential gets a reason, not the pointer to the sign-in** (#743, refs #721,
  `internal/platform/mcp/mcp.go`, `docs/auth.md`, `docs/api.md`, `web/admin/src/docs/content/reference/mcp-server.md`).
  Every `401` of `/mcp` carried the RFC 9728 `resource_metadata` pointer and an empty body, also when a key or token was
  sent and refused: a read-scope personal access token, a key of another site, a key in another header. A client then
  started the OAuth sign-in (a browser window, or a client registration that fails) instead of saying what was wrong. A
  request that sends a credential the server refuses now gets `401` with `WWW-Authenticate: Bearer` and the reason in
  `errors.message`, by the credential's shape: a key (a `Bearer` value that starts with `pk`) that is mistyped, deleted,
  expired, of another site, a read-scope token, refused by an organization's sign-in rules, or not checkable yet in the
  first seconds after a restart; a token that has expired, is of another site or realm, is refused by an organization's
  sign-in rules or cannot be checked yet; a credential outside `Authorization: Bearer` (another scheme, or a key in
  another header). Only a request without a credential gets the pointer, as before. A client signed in by OAuth whose
  token has expired still finds the metadata at the well-known URLs, both forms of which are served. Nothing that was
  accepted is refused, and a refused credential reaches no toolset. *Test.* `TestMCPRefusedCredentialSaysWhy` (the real
  app router: a read-scope token, another site's key, a wrong admin secret, a key with a character lost, a key in
  upper-case hex, a token that does not verify, a key in `X-Api-Key`, the `Token` and `Basic` schemes, a full-scope
  token refused by a sign-in rule and the same before the main realm is discovered: each `401` with its reason and no
  pointer, and each fails without the change; the same token with full scope and the admin key reach their toolsets; no
  credential gets the challenge).
