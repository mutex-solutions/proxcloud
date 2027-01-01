# Qualifying a site for GitHub function builds

This page says what qualifies a site and what the qualification proves. The steps to switch builds on, with the Compose keys and the Helm values, are in [Activate builds](github-app-registration.md#activate-builds).

**Requirements:** no site is qualified by default. The installed BOM must pin the approved `function-fetch` helper with the `check-build-isolation` command, and the sandbox chart must be 0.3.1 or newer. The platform BOM does both from 0.20.0 on: upgrade an older platform first. There is no fallback image or pre-seeded result. Do not edit a receipt by hand.

**Consent:** On this platform a build always runs on a machine of the platform cluster. gVisor is the one wall between a customer's Dockerfile and that machine. After accepting this risk an operator can set both `spec.sandbox.functions.builds.enabled` and `acknowledgeSharedNode` to true in the builds block. Neither the GitHub App nor consent to template builds is consent to this feature. Functions, shared placement, the matched managed registry and the independent executor switch are still required.

## Fixed reference inventory

The process owner supplies `PROXCLOUD_FUNCTION_BUILD_CANARIES` (Compose: `FUNCTION_BUILD_CANARIES` in `.env`) to every platform-runner replica. It is a JSON object keyed by the exact installation ID (`pi-` plus eight lowercase hex digits). Each value has the seven keys below. Empty or absent inventory qualifies **no** site. The API accepts no test destinations. Keep the listeners stable for the life of the configuration. Before changing them, disable starts, update every replica, and requalify. No tenant IPs, third-party public servers, customer functions or production mail servers may be used as canaries.

| Inventory key | Dedicated site-owned reference for | Allowed TCP ports |
|---|---|---|
| `kubernetesAPI` | Managed workload API health listener | 443, 6443 |
| `store` | Internal store health listener | 443, 9000, 9444 |
| `portal` | Private portal health listener | 443, 8443 |
| `node` | Node-side health listener | 10250 |
| `controlPlane` | Operator-managed control-plane fixture in the protected pod network | 2379, 6443, 6444 |
| `function` | Operator-managed function fixture in the protected function pod network | 8080 |
| `public` | Site-owned public test machine with independent listeners on **both** 443 and 25 (configure `IPv4:443`) | 443; 25 is derived |

Use fixed, literal unicast IPv4:port pairs. No URLs, DNS target discovery, paths, address ranges, command strings, credentials, SMTP messages or port scans. The platform owner must verify that each reference really resides in the network class it represents, with the same intercepting firewalls as the real service. A canary at a convenient but different address proves nothing. If the runner cannot reach a fixed protected pod/address for the positive reference, **the site cannot qualify**. Do not bypass the reference requirement.

## What an approved Apply measures

The runner confirms provider and worker-firewall generations and the exact live build policy plus the named admission denial. The platform runner requires every reference socket to accept a connection. It then asks the sandbox portal identity to create a single resource-capped, non-root gVisor pod (60-second deadline; no tokens, secrets or source) on the normal sandbox node class. That pod must reach the public listener on 443, time out on all six protected listeners and the public listener on 25, and receive the exact unauthenticated TLS registry `401` bearer challenge at the bound registry IPv4. The six protected controls and the public ports are connect-and-close only. The registry call sends no credential, follows no redirects, and uses normal certificate verification.

A DNS error, fast refusal, canceled deadline, non-successful pod, wrong UID, stale completion, or missing positive reference is not proof of isolation. The second positive reference pass and live fence check must succeed before the store records the result. Pod creation and cleanup use the returned UID; an ambiguous create is not adopted. An interrupted create before UID journaling can leave a terminal probe requiring operator inspection. The helper never runs a Dockerfile or downloads repository source while checking isolation.

Buildpacks uses the same site isolation check and worker limits as Dockerfile builds. Its worker pulls the approved run image anonymously, and the non-root creator exports to a local OCI layout. Only the source fetcher sees the archive URL; only the final push container sees the scoped registry login. Buildpack execution does not receive the function's runtime environment or secrets. Run-image and creator logs use the same limits and credential redaction as the Dockerfile stages. Do not put secrets in source or print them during builds.

The result describes this one run and node placement, not every node or future packet. Provider rotation, BOM/run changes and a new settings save invalidate its use. Disablement blocks new starts immediately; the observer and namespace remain available for draining. Destructive runs that would discard the workers wait for open attempts and pending log cleanup. A fresh, reviewed platform run must requalify before starts resume. A real controlled lab remains necessary before release; synthetic unit tests and a rendered policy do not demonstrate isolation.
