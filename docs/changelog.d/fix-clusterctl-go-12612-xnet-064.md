### Security

- **The clusterctl image builds clusterctl and kubectl with Go 1.26.12 and golang.org/x/net v0.64.0** (was Go 1.26.11
  and x/net v0.62.0; `deploy/clusterctl/Dockerfile` and its two module patches; no product code). Fixes GO-2026-7051
  (CVE-2026-97044: excessive CPU in IDNA conversion of a long, invalid hostname in `net/http` and
  `golang.org/x/net/idna`) and GO-2026-7052 (CVE-2026-97047: excessive CPU in `httputil.ReverseProxy` and the HTTP/2
  server when a backend sends very many trailers) in both binaries. The builder stays on the Go 1.26 line upstream
  builds both releases with, by digest. x/net v0.64.0 requires x/text v0.44.0 (was v0.43.0) and newer x/crypto, x/sys
  and x/term; the patches also carry the x/mod, x/sync and x/tools versions `go mod tidy` picks with them.
  clusterctl v1.14.4, kubectl v1.35.10 and the provider manifests are unchanged, and the image version label stays
  `v1.14.4-2`, which no tag has published yet.
  - **No published image changes with this.** The BOM still pins `proxcloud-clusterctl:v1.14.4-1` until a tag
    `proxcloud-clusterctl-v1.14.4-2` publishes the new image and a reviewed change pins it.
