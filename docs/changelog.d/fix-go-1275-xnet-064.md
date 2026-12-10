### Security

- **Go 1.27.5 and golang.org/x/net v0.64.0** (was Go 1.27.4 and x/net v0.63.0; `go.mod`, `go.sum`, `test/policy`,
  `.github/workflows/test.yml`, every `golang:*-alpine` builder stage). Fixes GO-2026-7051 (CVE-2026-97044: excessive CPU
  in IDNA conversion of a long, invalid hostname in `net/http` and `golang.org/x/net/idna`) and GO-2026-7052
  (CVE-2026-97047: excessive CPU in `httputil.ReverseProxy` and the HTTP/2 server when a backend sends very many
  trailers). govulncheck reported both as reachable from the API and the sandbox binaries. The images get the fix with
  their next build.
