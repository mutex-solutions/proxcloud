### Upgrade notes

- **The customer realm gets the client `proxcloud-mcp`, and the MCP metadata names the customer realm only** (#776).
  The realm job of the chart, the Docker Compose install and the installer creates the client at this upgrade, with or
  without `auth.sso.enabled`; a client of that name made by hand is set to these settings. With
  `keycloakConfigCli.enabled: false`, create it yourself from `files/keycloak-sso.json`. The document at
  `/.well-known/oauth-protected-resource` no longer lists the operator realm: an MCP client that signs in by OAuth goes
  to the customer realm, as before for clients that took the first entry. Operators keep using an Admin API key.

### Added

- **MCP: a ready OAuth client for agents** (#776, `deploy/charts/proxcloud/files/keycloak-sso.json`,
  `templates/keycloak/config-cli.yaml`, `deploy/compose/keycloak-config/clients.json`, `docker-compose.yml` through the
  realm file). An MCP client that signs in to `/mcp` takes `proxcloud-mcp` as its client id, so the sign-in reaches
  the browser on a realm that refuses dynamic client registration (Keycloak's default): before, it ended there with
  "registration refused". The client is public (no secret), requires PKCE (S256) also where
  `keycloakConfigCli.requirePkce` is off, takes the standard flow only (no password grant, no implicit flow, no service
  account) and redirects only to `http://127.0.0.1` and `http://localhost` (any port). With per-organization SSO its
  tokens carry the `proxcloud-sso` scope. Checked by `deploy/tests/test_compose_production.py` (realm render, with and
  without SSO, with `requirePkce` off). The browser step of a stdio bridge is left to the release candidate's drill.

### Changed

- **MCP: the resource metadata names one authorization server** (#776, `internal/platform/mcp/mcp.go`). It named
  the customer realm and then the operator realm; MCP clients take the first, and an operator's token from an MCP
  client gets `403` on every admin tool. It now names the customer realm only (none when `auth.main` is not set).
  `TestResourceMetadataNamesOneServerPerAudience` checks it.
