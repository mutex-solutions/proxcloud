# Managed Vault: private one-voter chart

This is a disabled installation component, not a supported customer deployment.
The platform BOM does not select it. A normal render is empty. The enabled
example uses reserved addresses for **render tests only**. It requires
Kubernetes with StatefulSet claim retention, Cilium, MetalLB, `cluster.local`
DNS, a `system` node and a compatible RWO storage class. One voter tolerates
no failures. Restarting it interrupts service.

```sh
python3 tests/test_render.py -v
helm template vault . -n vault -f examples/values-enabled.yaml
```

The tests need Helm and PyYAML. With Linux, OpenSSL and `haproxy` on PATH
(or `HAPROXY` pointing to it) they also parse the generated configuration
with an ephemeral in-memory test certificate. This is not a runtime test.

## Installation contract

Use only the dedicated `vault` namespace. For installation `pi-1234abcd`,
let `N` be `bao-pi-1234abcd`. Before scheduling, the installation controller
must verify ownership and supply these existing Secrets out of band:

| Secret | Required entries |
| --- | --- |
| `N-tls` | `tls.crt`, `tls.key` for `N-0.N.vault.svc`, signed by the server CA. |
| `N-edge-tls` | `tls.crt`, `tls.key` for `privateHost`; `client-ca.crt` dedicated to the portal's private client; `server-ca.crt` for the voter. |
| `N-seal-<sealID>` | Immutable Opaque Secret with one entry, `current.key`: exactly 32 binary bytes bound to one permanent [static seal](https://openbao.org/docs/configuration/seal/static/) generation. |
| `N-bootstrap` | Only on first initialization: `initialize.json` with the installation's one-use [initialization](https://openbao.org/docs/configuration/self-init/) steps. Never create a second audit device at `to-stdout`. |

The private edge accepts only portal IPv4 `/32` sources, the recorded SNI
and Host on port 9445, a verified client certificate and the method/path
shapes implemented by `internal/cloud/vault`. The exact `GET /v1/sys/health`
check uses mTLS only, rejects a Vault token and has no namespace selector.
It checks active status, the version and the recorded cluster ID, not custody
or backup readiness. The edge logs route labels, not
URLs. The root-scoped Raft route accepts a snapshot GET and ordinary restore
POST, never forced restore. A snapshot reader must not have restore permission.
There is no public 443 service, native handler, UI or OIDC callback.
The server's [declarative file audit device](https://openbao.org/docs/configuration/audit/)
writes to stdout, with retention controlled by the site's kubelet and log
collection. Restrict namespace and log access to trusted platform operators.

`bootstrap` defaults to false. An empty disk without the one-use file stays
uninitialized and unready. Only after verifying a fresh, owned disk may the
controller request the bootstrap mount. After verifying identity and setup,
remove bootstrap privileges and the Secret, render without it, and explicitly
replace ordinal zero (`OnDelete`). Confirm the original cluster ID on restart.
Never bootstrap a replacement for a missing disk. Retain the claim, server and
its network fence until an approved data-removal flow confirms ownership.
Coordinate TLS renewals with an edge rollout and a controlled voter restart.

Initialization, custody, backup and restore, provider registration, public
traffic, renewal automation and three-voter operation are **not** supplied
by this chart. Do not admit project data until those lifecycle gates and the
one-voter restart, audit and restore drills have passed.

The unmodified server runs as a separate process. [OpenBao 2.7.4 source and
notices](https://github.com/openbao/openbao/tree/v2.7.4), [MPL-2.0](https://github.com/openbao/openbao/blob/v2.7.4/LICENSE).
The edge uses the same HAProxy digest as `proxcloud-services-gateway`.
