### Security

- **Sandbox chart 0.2.5 runs a proxy and a runtime built with Go 1.27.5 and golang.org/x/net v0.64.0**
  (`deploy/charts/proxcloud-sandbox/values.yaml`, `Chart.yaml`; [charts README](deploy/charts/README.md)). Chart 0.2.4
  pins `proxcloud-sandbox-proxy:dev-72b8c7a` and `proxcloud-sandbox-runtime:dev-e039f98`, built with Go 1.27.4 and x/net
  v0.63.0, so the Go 1.27.5 move of the product (GO-2026-7051, GO-2026-7052) did not reach a platform's sandbox-proxy,
  which serves tenant sandboxes and functions through `httputil.ReverseProxy`, nor its sandbox nodes. 0.2.5 pins the
  builds of `main` `a87bff35` by digest:
  `proxcloud-sandbox-proxy:dev-a87bff3@sha256:d2d51b4d928605c5150a3569767f028541dc0cbc61fd32b6e9365400b81ff05b` and
  `proxcloud-sandbox-runtime:dev-a87bff3@sha256:f6c63b30d7d0a164183b2811ca1b50812986b5753f3b5bbcba65acef34abd218`
  (linux/amd64). Both were built from `golang:1.27.5-alpine`; `go version -m` of the pulled binaries reads go1.27.5
  (`sandbox-proxy`, `envd`, `sandbox-init`, `sandbox-netguard`) and x/net v0.64.0 (`sandbox-proxy`). Each scan before
  push found no blocking HIGH or CRITICAL, and the tags and digests read back from GHCR match the builds' pushes. Every
  render is that of 0.2.4 but for those two image lines: the move from 0.2.4 replaces `sandbox-proxy` one replica at a
  time (with its drain) and rolls `node-setup` one node at a time with the same script and containerd config
  ([managed-sandbox.md §4.1](docs/managed-sandbox.md#41-sandbox-proxy)). The chart is not published and no platform BOM
  pins it here: its tag comes first, then a BOM pin with its digest and `upgradeFrom`. Not run on a cluster.
