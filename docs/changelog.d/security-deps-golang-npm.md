### Security

- **The otel Go modules move to v1.47.0 and cel-go to v0.29.0.** The root module's otel, otel/metric and otel/trace go
  from v1.44.0 to v1.47.0, and `test/policy`'s otel, otel/sdk, otel/trace, the otlptrace and otlptracegrpc exporters
  (from v1.34.0) and `github.com/google/cel-go` (from v0.26.0) follow the same versions; `go mod tidy` brings the
  matching otelhttp, genproto, protobuf and grpc-gateway versions with them. Fixes GHSA-q7gw-24fr-5p69 (otel trace:
  unbounded attribute count could exhaust memory), GHSA-8wmf-6v46-5gfg (otel otlptracegrpc exporter) and
  GHSA-gcjh-h69q-9w9g (cel-go: a crafted program could hang or consume excessive memory) in both modules' graphs
  (`go.mod`, `go.sum`, `test/policy/go.mod`, `test/policy/go.sum`). No `go` directive changes: every fixed version
  builds with the toolchain the repo already pins.
- **The mcp-gateway template's npm overrides lift zod, minimatch, glob and uuid to fixed releases.** One version each
  across every MCP server's tree: zod 4.6.7 (GHSA-mrhx-c7xc-m3w5, high), minimatch 11.0.10 (GHSA-3924-r96c-gp9w,
  GHSA-c859-jr93-m5j4, GHSA-g3hv-75wg-m249), glob 14.0.9 (GHSA-c6wh-w8c3-cv3g, GHSA-3g3m-2fjr-6pw4) and uuid 14.0.3
  (GHSA-w5hq-g745-h8pq). They were transitive pins under the servers (zod 3.25.76/4.3.6, minimatch 3.1.5/5.1.9/9.0.9/
  11.0.8, glob 7.2.3/10.5.0, uuid 8.3.2 in the lock before), so the fix goes through `overrides` in package.json and
  the lock is regenerated; the Dockerfile's version check now fails the build unless all four are at the fixed version.
  Each lifted package declares Node engines the pinned Node 22 donor satisfies. `npm audit` on the tree reports no
  vulnerability (`deploy/templates/mcp-gateway/package.json`, `package-lock.json`, `Dockerfile`).
  - **No published image changes with this.** `deploy/templates/images.yaml` still pins the current
    `sandbox-mcp-gateway` image digest until a build publishes the new one and a reviewed change pins it.