### Fixed

- **A proxy that buffers no longer holds the MCP event stream** (#712, `internal/platform/mcp/mcp.go`,
  `deploy/charts/proxcloud`, `deploy/compose/README.md`, `docs/api.md`). A client that speaks protocol version
  2026-07-28 opens a notification stream when it connects (`POST /mcp`, `subscriptions/listen`). The server answers one
  event of about 200 bytes and keeps the stream open and silent. The answers of `/mcp` carried no `X-Accel-Buffering`
  header, so an nginx that buffers and speaks HTTP/1.0 to the API (the defaults of nginx 1.27.5; a 1.30 with
  `proxy_http_version 1.0`) held that event until the stream ended, and the client waited out its own limit before the
  connect went on: 60.2 s to "tools listed" in 9 of 9 runs, 0.17 to 0.23 s in 9 of 9 with the fix, against the same
  proxies. Every answer of `/mcp` now carries `X-Accel-Buffering: no` and `Cache-Control: no-cache, no-transform` (the
  second was already on the answers that carry a result; it is new on the others: the `202` of a notification and the
  refusals `400`, `401`, `403` and `405`). The headers are set on the writer itself, not through a wrapper, so every
  event is still flushed as it is written. Nothing else of an answer changes: no status, no body. The chart
  (`values.yaml` at `api.ingress` and `gateway.timeouts`, the Ingress template, the README's "Exposure") and the Compose
  README say that the edge of the API hostname must not buffer `text/event-stream`; the Ingress template sets no
  buffering annotation, because nginx obeys the header and an annotation would turn buffering off for every route of the
  host. Not done: the MCP library's keep-alive. On this stateless endpoint it cannot send its ping, and it then closes
  the open stream after one interval (tried: the stream ended after 0.5 s with an interval of 0.5 s), so an edge with an
  idle timeout still ends a quiet stream. *Test.* `TestMCPAnswersAreNotHeldByAProxy` (the real app router on a real
  listener: both headers exactly once on the `401`, on `initialize`, on `tools/list` in both protocol versions and on
  the listen stream, and the stream's first event read while its handler still runs; it fails without the header, and it
  fails when a middleware hides `http.Flusher`). Measured with two local builds of the app router (before and after)
  behind nginx 1.27.5 and 1.30.7 containers, with the MCP client library `@modelcontextprotocol/client` 2.2.0 and with
  the TypeScript SDK client 1.32.2 (which opens no such stream: 0.14 to 0.19 s before and after). Not checked on a lab.
- **The resource metadata of the MCP endpoint is served in its path form too** (#712, `internal/platform/mcp/mcp.go`,
  `pkg/auth/auth.go`, `docs/auth.md`). `GET /.well-known/oauth-protected-resource/mcp` answers the document of
  `/.well-known/oauth-protected-resource`, without a credential: RFC 9728 puts the resource's path after the well-known
  name, and a client that builds the URL that way was answered `401` (`404` with a token). An added route; the root form
  and the `401` of `/mcp`, which names the root form, are unchanged. *Test.* `TestMCPResourceMetadataInBothForms`
  (through the real router and its gate: the same body and content type, and no other path under the name is opened).
- **A console answers `404` for `/mcp` and under `/.well-known/`** (#712, `web/nginx.conf`,
  `web/tests/test_runtime_baseline.py`, `docs/frontend-runtime-baseline.md`). Both consoles answered every unknown `GET`
  with their page and `200`, and `POST /mcp` with `405`. An MCP client given a console hostname in place of the API's
  then read HTML as metadata, or as an event stream. These paths are not a console's (the MCP endpoint is on the API
  hostname, a `/.well-known/` document belongs to the API or the identity provider), so both consoles now answer them
  `404`, for every method. No route of the consoles changes: the app's own paths and deep links still get the page
  (`/dashboard`, `/p/<project>/servers`, `/system/hmac-keys`, `/docs/reference/mcp-server`, and paths that only start
  like the two, `/mcp-server`, `/well-known/x`), and files answer as before. *Test.* `ConsoleRoutesTests`
  (`web/nginx.conf` served by the nginx of the runtime image over stand-in files: `nginx -t`, then a table of 18
  requests; with the old file 8 of them fail).
- **The MCP reference page and the agent onboarding guide say how to connect, and what to check when it is slow** (#712,
  `web/admin/src/docs/content/reference/mcp-server.md`, `docs/onboarding-with-an-agent.md`). The URL is the API hostname
  plus `/mcp`, not a console's. Direct HTTP with a static `Authorization` header is the configuration to use; a bridge
  command is not needed, and one that is used needs the identity provider's hostname to answer from the machine that
  runs the agent (measured with `mcp-remote` 0.17.4 and a valid key: about 20 s, four waits of 5 s, when that hostname
  does not answer; 2.5 s when it does; 0.6 s for direct HTTP). A site on a private address needs the agent on that
  network. A new section "If connecting is slow" has four `curl` checks (the `401` of `/mcp`, the metadata document, the
  identity provider's metadata, `tools/list` with the key) and what each result means.
