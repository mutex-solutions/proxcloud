### Security

- **SSO discovery counts a caller by its own address unless the peer is a proxy** (#749, refs #597,
  `internal/platform/sso/handler.go`). The limit of `POST /api/v1/auth/sso/discover` (30 a minute per address) took
  the last `X-Forwarded-For` hop from any peer, so a caller that reached the API without a proxy chose its own
  bucket. The header is now read only when the peer is on a private or loopback address, where the chart's gateway,
  the Compose install's Traefik and the development stack put the proxy; any other peer is counted by its own
  address. Nothing changes for those installs. `TestClientIPIgnoresForwardedForFromAPublicPeer`.
- **The customer console no longer sends its ID token to `POST /user`** (#749, refs #597,
  `internal/platform/account/account.go`, `web/client/src/lib/auth.tsx`). It sent the token in the form field
  `id_token`, which the API only checked for presence; it now sends the marker `init=1`. The API reads the field from
  the body only (`init`, or `id_token` from a console page loaded before the upgrade). A field in the query string,
  which access logs keep, is not read: such a call answers like a call without the field (the user, created on first
  sight, not refreshed from the token). `TestUserInitReadsTheBodyOnly` (integration step of the CI job `go-test`).

### Changed

- **Go: `go.mod` names the release toolchain, and CI runs govulncheck** (#749, refs #597, `go.mod`,
  `.github/workflows/test.yml`, `docs/ci-release.md`). `toolchain go1.27.4` is the Go the images build with. The job
  `go-test` runs govulncheck v1.10.0 with it: a known vulnerability of the standard library or of a module the code
  calls fails the job. A local build with an older Go fetches go1.27.4 (`GOTOOLCHAIN=auto`, Go's default).
- **The development stack's Keycloak realm returns a sign-in to the dev ports only** (#749, refs #597,
  `deploy/dev/keycloak-realm.json`, `docker-compose.yml`, `docs/development.md`). The two console clients took any
  redirect URI, web origin and post-logout URI (`*`). They now take their console's port (8082, 8083) on `localhost`
  and on `PROXCLOUD_HOST`, and Vite's (5173, 5174) on `localhost`; origins and post-logout URIs follow them (`+`).
  `sslRequired` stays `none`: the stack is plain http. The compose file and the guide say to never import the file
  into a Keycloak anyone else can reach. Checked with Keycloak 26.8.2: an outside redirect or post-logout URI answers
  `400`, the dev ones and an address set as `PROXCLOUD_HOST` reach the login page. `DevRealmTests`.
