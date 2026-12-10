### Changed

- **Twelve dependency updates merged on 2026-12-10 without a batch pull request**, the Dependabot pull requests #803,
  #804, #805, #807 to #813, #816 and #817, merged into `main` directly; the batch pull request of that day (#PRNUM)
  writes their entry. Go modules (`go.mod`, `go.sum`): `github.com/aws/smithy-go` 1.28.13 (#816, was 1.28.10),
  `github.com/aws/aws-sdk-go-v2/service/ecr` 1.70.1 (#813, was 1.69.1, with `github.com/aws/aws-sdk-go-v2` 1.49.0) and
  `github.com/coder/websocket` 1.8.16 (#817, was 1.8.15). Customer console (`web/client/package.json` and its lock
  file): `lucide-react` 1.88.0 (#805, was 1.73.0), `@stripe/stripe-js` 10.5.0 (#811, was 10.4.0), `oxlint` 1.96.0
  (#807, was 1.95.0) and `@playwright/test` 1.65.2 (#809, was 1.65.1). Operator console (`web/admin/package.json` and
  its lock file): `radix-ui` 1.8.2 (#804, was 1.8.1), `vite` 8.4.1 (#812, was 8.3.8), `oxlint` 1.96.0 (#808) and
  `@playwright/test` 1.65.2 (#810). The integration test image `test/integration/images/ubuntu-26.04.Dockerfile`
  moves to the newer `ubuntu:26.04` digest `a8417de` (#803, was `d66b366`).

- **Seventeen dependency updates (2026-12-10)**, the open Dependabot group pull requests #837, #838 and #841 taken
  together (#PRNUM). Go modules (`go.mod`, `go.sum`): `github.com/google/go-containerregistry` 0.22.1 (was 0.20.3),
  `github.com/coreos/go-oidc/v3` 3.22.0 (was 3.21.0), `golang.org/x/crypto` 0.60.0 (was 0.59.0),
  `github.com/aws/aws-sdk-go-v2/credentials` 1.21.7 (was 1.21.4) and `service/s3` 1.117.1 (was 1.116.1); the module
  minimum stays `go 1.26.0`, and go-containerregistry no longer pulls in `docker/distribution`,
  `stargz-snapshotter/estargz`, `go-homedir` and `tar-split`. Customer console (`web/client`): `radix-ui` 1.8.3,
  `recharts` 3.11.3, `vite` 8.4.1, `shadcn` 4.24.1, `@tanstack/react-query` 5.108.6, `@vitejs/plugin-react` 6.3.1,
  `@axe-core/playwright` 4.14.1, `@types/node` 26.6.11, `@fontsource-variable/ibm-plex-sans` 5.3.1 and
  `@fontsource/ibm-plex-mono` 5.3.2. Operator console (`web/admin`): `radix-ui` 1.8.3, `lucide-react` 1.88.0,
  `shadcn` 4.24.1, `@tanstack/react-query` 5.108.6, `@vitejs/plugin-react` 6.3.1 and the two fonts as above. No
  runtime minimum moved. The only packages new to a lock file are `@radix-ui/utils` (MIT, both consoles) and
  `napi-windows-process-start-time` (MIT, `web/client`). recharts 3.11.3 brings `victory-vendor` 38.1.1 to the
  customer console as #835 did to the operator console, so its `/third-party-licenses.txt` now carries the
  BSD-3-Clause text too. What changes with them:
  - **go-containerregistry 0.22.1 reads the scheme of a registry from the request its answer carries**
    (`resp.Request`): a ping answered for an `http` request marks the registry insecure, and an upload `Location`
    that points to another host at a private or link-local address is refused. The import guard
    (`internal/sandboximport`) hands the request unchanged to the real transport, which sets that field, so imports
    and mirrors behave as before and the guard is unchanged. The test transports of `import_test.go` and
    `transport_test.go`, which rewrite requests to a local `http` server, now put the caller's request back on the
    response, as `mirror_test.go` already did.
