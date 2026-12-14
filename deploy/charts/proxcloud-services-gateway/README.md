# Managed-services gateway: S3

Chart 0.1.0 is **off by default**. There is no installer, publishing workflow, image pin or platform BOM entry for it.
`enabled: false` renders no objects. This is an offline chart contract, not an instruction to expose a store.

## Inputs and integration boundary

With `enabled: true`, use a single DNS label as the Helm release name. Dotted names are rejected rather than
mapped to a name that might already exist. Supply the following inputs. Helm validates their shape, not their
provenance or availability:

- `image`: a reviewed HAProxy image by `registry/repository@sha256:<64 lowercase hex digits>`, no tag. No image is
  included or recommended. The eventual pin needs licence, advisory and build review. It must provide `haproxy` on
  `PATH`, TLS with separate key loading, the bandwidth filter and support for non-root UID 10001. Validate the config
  with that build before use; Helm does not parse HAProxy syntax.
- `address`: one IPv4 address reserved in the MetalLB pool. The only Service port is 443, with local external traffic
  policy and no data NodePorts. The two replicas prefer distinct `system` nodes, but may share a node on a small site.
- `s3.hostname`: a single lower-case `s3.<site domain>` with DNS pointing at **that** address. No wildcard or bucket
  subdomain. Both TLS SNI and Host must match (Host may include `:443`). There is no default backend.
- `s3.tenantNamespace` and `s3.internalNamespace`: the namespaces of `objectstore` and `objectstore-internal`,
  respectively. Use the component names, not their order in the validated platform BOM. The gateway's release
  namespace and both store namespaces must be distinct DNS labels, excluding `default`, `openshift` and `kube-*`.
  The internal name is only compared, never rendered. The chart cannot verify ownership or detect swapped inputs;
  the platform must derive these values from the BOM, not an installation form.
- `tlsSecretName`: an existing `kubernetes.io/tls` Secret in the release namespace, with `tls.crt` covering the name
  and `tls.key`. HAProxy reads the mounted pair at startup. Rotate by changing the Secret name or replacing the pods;
  updating a Secret in place does not reload HAProxy. Clients must trust the issuer.

The only upstream is HTTP `objectstore.<tenant namespace>.svc.cluster.local:9000`, a **tenant-only** ClusterIP
Service. A later platform change must supply it, disable the RustFS console and permit traffic from the gateway
namespace to that service while restricting direct backend access. The gateway does not provision or verify those
controls. It has no API token, S3 credentials, admin exception or route to `objectstore-internal`. Use a separate
private `adminApiUrl` for the portal. Do not put backup buckets on this instance. The gateway's TCP readiness probe
checks its listener, not S3 availability.

## Request contract

- Clients use path-style HTTP/1.1 over TLS 1.2 or newer. Host, path, query order, Authorization, `x-amz-*` and the
  payload are not rewritten. The store validates SigV4, presigned URLs and bucket policies. Do not sign forwarding
  headers: the gateway replaces client address and protocol headers and removes `X-Forwarded-Host`. Source addresses
  can be shared after NAT; do not rely on `aws:SourceIp` as tenant identity.
- Only GET and HEAD at `/`, or GET, HEAD, PUT, POST, DELETE and OPTIONS at a bucket or object. The first component
  must be a literal lower-case bucket name. The `reserved` ACLs in [the configuration](templates/haproxy.cfg.tpl)
  reserve whole first components, including `rustfs`, `minio`, `console`, `admin` and diagnostic paths. Keep these
  names out of bucket allocation. Recheck the list against the upstream routes at every pin. Dot segments, encoded
  separators, encoded percent signs, NUL, backslashes and raw fragments are refused rather than normalized. Other
  escapes and repeated slashes inside keys are kept. Some otherwise valid S3 keys are therefore not supported.
- `s3.maxBodyBytes` (1–1,073,741,824; default 64 MiB) bounds **each request**, including multipart parts. Use multipart
  for larger objects. PUT and POST need a Content-Length, even for zero bytes. HTTP transfer coding, including chunked
  requests, and upgrades are refused. Use a client that knows part lengths. Timeouts are 10 s for headers and keep-alive,
  5 s for connection and queue, 60 s for client/server inactivity (not total upload duration).
- `s3.requestsPerSecond` (1–10,000; default 100) applies to all requests, not just signed ones. The source-IP table is
  per replica, not a global or per-tenant quota. Each pod allows 1,024 connections. Downloads are limited to 10 MiB/s
  per stream. JSON access logs to stdout record the validated host, bucket, method, status and bytes sent, never the
  object key, query or authorization headers. These are not billing records.

## Local checks

From the repository root, with Helm 3, Python 3 and PyYAML:

```sh
helm lint --strict deploy/charts/proxcloud-services-gateway
helm template review deploy/charts/proxcloud-services-gateway  # no manifests
python3 -B deploy/charts/proxcloud-services-gateway/tests/test_render.py -v
go test ./internal/platformlife -run '^TestServicesGatewayNamespaces$'
```

The tests lint and render the enabled chart with a synthetic digest and reserved `.invalid` name, check rejected
values and inspect the resulting manifests and ACLs. They do not pull an image, start HAProxy, send requests or
verify runtime interoperability, including multipart transfers or signatures.
