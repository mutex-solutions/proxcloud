# Frontend builder and static runtime baseline

## Bounded selection

The shared [frontend Dockerfile](../web/Dockerfile) selects Node **24.22.2-alpine**
for the builder and NGINX stable **1.30.9-alpine** for the final static server.
Both client/admin builds use it. The [SPA test workflow](../.github/workflows/test.yml)
selects exact Node `24.22.2`; its prior floating `24` choice did not identify a patch.
This removes an end-of-support Node 20 builder and the older NGINX 1.27 series from
these source defaults without changing runtime configuration or frontend packages.

The final stage also runs `apk upgrade` on the Alpine packages a published NGINX
tag can lag on: `libxslt`, `libxml2`, `libssl3` and `libcrypto3`. Add a package
there when the image scan finds a fixed Alpine revision the base tag does not ship
yet, and move to a newer NGINX tag only when one carries that revision.

These are compatibility candidates within supported lines, not a claim that all
runtime OS packages/dependencies or every sandbox template are latest or safe.
The separate MCP and template runtimes are not changed. The existing Vite 8.1.6
lock graph, application sources, NGINX configuration, entrypoint, public-config
format, permissions normalization and port 80 are unchanged.

## Metadata and immutable identity observations

Parent retrieved official Node release metadata and checksums on **2026-11-11
Asia/Saigon**. Node `v24.22.2` is Krypton LTS, dated `2026-10-27`. The official
Linux/x64 archive SHA256 is
`48cc0e21e048790e54c0cf5749c2725005313d652651c40b7a21feb9697aaf75`.
These sources are [Node releases](https://nodejs.org/download/release/index.json)
and [release checksums](https://nodejs.org/download/release/v24.22.2/SHASUMS256.txt).

Public registry index metadata was read without pulling or running image layers (the
NGINX row on 2027-01-02, with the move from 1.30.7 for the security fixes of 1.30.8
and 1.30.9):

| Candidate image | Observed index digest |
| --- | --- |
| `node:24.22.2-alpine` | `sha256:a34ab6d7f6f4813f4d0c5469d74685604b962fbdbf5793a7bc7b4998ecb867c8` |
| `nginx:1.30.9-alpine` | `sha256:83cc137be6094da4a311e2882a048eb15d463ff06250f4c05dd611d27468bdce` |

The Dockerfile still uses exact version tags, not digest references. Metadata
availability is not image contents, Alpine native-module compatibility or a
successful NGINX startup. The separately staged Node archive is a glibc Linux
build; tests using that archive must not be described as Alpine builder coverage.

## Required validation distinctions

[The baseline test](../web/tests/test_runtime_baseline.py) checks exact
Dockerfile versions, preserved multi-app copy/entrypoint contract and the hosted
Node selection. It also runs `web/docker-entrypoint.sh` for both consoles with its
output folders moved and nginx replaced by a no-op, with a quote, a backslash, `<`
and a newline in the runtime values: `config.js` must read back as the same
strings, and the generated headers must hold `nosniff`, `X-Frame-Options: DENY`
and a Content-Security-Policy whose `script-src` allows no inline script or
`eval`. The installer workflow runs it using its existing Python/PyYAML
environment. One part needs Docker (`ConsoleRoutesTests`; skipped outside CI on a
machine without it): `web/nginx.conf` is served by the nginx of the runtime
stage's base image over three stand-in files, `nginx -t` must pass, and a table
of paths must answer as a console should: `404` for `/mcp` (any case) and
`/.well-known` itself or anything under it (they belong to the API and the identity
provider), the page for
the app's own routes and deep links, and files as before. It is not an execution
of a built image or of a browser: the image's own busybox shell and its nginx
serving the built files are what `web/test-public-file-modes.sh` checks, against
built images and outside CI.

Before merge, record independently reviewed source identity and all repository
local gates with actual Node 24.22.2 and Vite 8.1.6 bytes. Cached Node 22 builds do
not count toward the new runtime. Preserve exact client/admin locks and use
bounded isolated output/caches with no host package installs.

Separately verify both actual Alpine builder and final NGINX image: native
module selection, bundle build, NGINX `-t`/version, generated public config,
index and asset content/types, SPA deep-link fallback and cache headers. A Vite
preview login smoke cannot substitute for that actual static-server boundary.
No live identity login, provider mutation or new workload is required to review
this source change. Missing image-runtime evidence stays an explicit release
prerequisite rather than an invented pass.

No image publication, release dispatch or deployment is performed by changing
these source defaults. Dependency advisories and OS image scanning remain separate
from source-version selection; no zero-vulnerability or all-components-latest
assurance is given.
