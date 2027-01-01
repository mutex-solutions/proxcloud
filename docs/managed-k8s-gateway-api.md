# Managed Kubernetes: NGINX Gateway Fabric and Gateway API

New managed Kubernetes clusters may opt into **NGINX Gateway Fabric**, not the
retired ingress-nginx controller. The software/chart is named
`nginx-gateway-fabric` (not `nginx-fabric-gateway`). This change does not migrate
existing Ingress objects, DNS, certificates, addresses or traffic.

## Source and version contract

| Component | Fixed source pin | Scope |
| --- | --- | --- |
| ProxCloud tenant cluster chart | `0.1.10` | New Gateway Fabric values/CRD carriers; existing Applications keep their own pin |
| NGINX Gateway Fabric | chart/software `2.8.1` | OCI `oci://ghcr.io/nginx/charts/nginx-gateway-fabric` |
| Gateway API | **Standard `v1.6.3`** | Ten CRDs plus safe-upgrade admission policy/binding in each opted-in tenant |
| Kubernetes floor | `1.32` in the supported `1.x` family | The controller chart's declared floor, not proof of every addon combination |
| CAAPH | repository BOM `v0.6.4` | Management-side HelmChartProxy delivery; actual deployment must be checked separately |

These pins were verified against official upstream metadata on 2026-11-10 UTC.
Latest is a dated observation, not a floating value. The actual NGF OCI chart and
images remain version-tag pinned rather than digest-certified by this change.
No public ProxCloud `0.1.10` publication or live tenant installation is implied.
The platform explicitly sets `nginxGateway.productTelemetry.enable=false`; this
privacy override differs from the upstream default and creates no telemetry opt-in.

Official evidence: [NGF release](https://github.com/nginx/nginx-gateway-fabric/releases/tag/v2.8.1),
[chart contract](https://github.com/nginx/nginx-gateway-fabric/tree/v2.8.1/charts/nginx-gateway-fabric),
[installation prerequisites](https://docs.nginx.com/nginx-gateway-fabric/install/helm/),
[Standard resources](https://github.com/kubernetes-sigs/gateway-api/tree/v1.6.3/config/crd/standard).

## C1 — Actors and ownership

- The platform operator owns the offered controller/chart pins and tenant CRD lifecycle.
- A project cloud manager chooses the curated `nginxGatewayFabric` boolean addon.
- The cluster administrator owns application `Gateway`, `HTTPRoute`/other supported
  routes, listener TLS Secrets and DNS. Installing the controller is **not** an
  application exposure request.
- Legacy ingress owners retain their existing release until a separately reviewed
  traffic migration/decommission. Ordinary metrics or certificate edits cannot
  uninstall it.

## C2 — Where resources are applied

```text
Client create or add-on edit
  -> authenticated project cloud-management / owned-cluster gate
  -> actual provider/cluster chart pin + Kubernetes version checks
  -> existing management-cluster ArgoCD Application
      -> tenant-scoped ClusterResourceSet + 11 pinned schema carrier Secrets
          -> Gateway API Standard resources in that TENANT cluster
      -> CAAPH HelmChartProxy (OCI NGF 2.8.1)
          -> NGF extension CRDs + controller + nginx GatewayClass in that TENANT
              -> user-created Gateway/Routes/TLS -> tenant LoadBalancer service
```

No management-cluster Gateway API CRD, GatewayClass, application Gateway or route is
rendered directly. No new ProxCloud management RBAC grant is needed: its existing
Application CRUD remains the write surface; CAPI/CAAPH use their established tenant
credentials. No PVE credentials, secret value or kubeconfig enters addon values.

## C3 — API, chart and compatibility rules

The modern menu is `metricsServer`, `certManager`, `nginxGatewayFabric` and, from
cluster chart `0.3.3`, `nvidiaDevicePlugin` ([node groups with GPUs](managed-k8s.md#gpu-node-groups-in-the-cluster-chart)). Gateway
Fabric defaults **off**, matching the former optional controller policy. New create
accepts an older client's harmless `ingress:false` but rejects `ingress:true`.
A selected NGF addon requires provider chart `0.1.10+` before any infrastructure
reservation, and is revalidated by the service before management writes.

Existing clusters use their **actual Application pin**, not a newer provider pin.
Selecting NGF on chart `0.1.9` is refused rather than silently ignored. An explicit
platform update changes only the pin/ordinary existing values; it does not translate
Ingress objects or enable NGF. A chart change cannot move an enabled NGF cluster
below `0.1.10`.

`SET_ADDONS` merges only curated booleans into current known choices. Omitted
newer choices survive requests from an older client. Unknown request keys and
malformed stored known blocks are rejected; old operator-only/credential-push
entries are not round-tripped. A legacy raw `addons.ingress` block is preserved
verbatim. A request that changes that legacy boolean is refused with an explicit
migration/decommission requirement. Legacy ingress and NGF cannot both be enabled
through this path.

The retained legacy HelmChartProxy keeps its original name, release, namespace,
repository and `4.13.3` pin. This compatibility retention is **not** a claim that
retired ingress-nginx is safe or supported; it avoids destroying current traffic
as a side effect of an unrelated edit. Do not create new legacy installations.

## C4 — CRD delivery and readiness

The upstream NGF chart contains its own `gateway.nginx.org` extension CRDs, **not**
Gateway API Standard CRDs. The exact Standard resources are vendored under
`deploy/charts/proxmox-kamaji-cluster/files/gateway-api/v1.6.3`, from immutable
upstream commit `c0836133e24073fcdcdbb1713aba3cc73a89d0b5`, with per-file URL/size/SHA-256
provenance and Apache-2.0 license.

The aggregate Standard bundle exceeds one MiB. Each of its eleven source files is
carried in a separate resource-set Secret below Kubernetes' decoded Secret size
limit; the safe-upgrade file preserves both admission-policy documents. No remote
shell Job or runtime schema URL is introduced. The Gateway API carriers and CRS
have `Prune=false`, so disabling the controller cannot remove shared CRDs/routes.
The [carrier sync fix](https://github.com/mutex-solutions/proxcloud/issues/824)
is separate from the initial Gateway Fabric support in chart `0.1.10`: it is in
chart `0.1.21` (published 2026-12-10) and later, not in `0.1.20`. The platform BOMs from `0.15.0-rc.1` to `0.16.1`
pin `0.1.21` for new tenant clusters, those of `0.17.0-rc.1` to `0.17.1` pin `0.2.1`, those of `0.18.0-rc.1` to `0.18.1` pin `0.3.2`, those of `0.19.0-rc.1` to `0.19.1` pin `0.3.3`, that of `0.20.0-rc.1` pins `0.3.5`, and those up to `0.14.3` pin `0.1.20` or older. An existing cluster keeps its chart until its own chart upgrade.
Only the carrier Secrets opt into server-side
apply: the HTTPRoute schema alone is larger than Kubernetes' 256 KiB annotation
limit, so client-side apply cannot record it in `last-applied-configuration`.
The carrier uses base64 `data` rather than `stringData` for stable field ownership;
CAPI receives the same schema bytes. Existing Applications keep their chart pin.
CAPI resource-set removal does not itself delete applied tenant schemas either.
Schema retirement is a separate explicit operation, never addon cleanup.

**There is no strict cross-controller install order.** CRS and CAAPH reconcile
independently. If NGF's first Helm install runs before Standard CRDs are established,
Helm discovery fails and CAAPH retries. The reviewed CAAPH path installs again when
no release was recorded, or upgrades a failed release; eventual convergence is
not a readiness fence. NGF's Helm proxy waits for its release, but readiness still
requires observing CRS applied resources, successful Helm release/controller and
`GatewayClass/nginx` Accepted. No create response alone proves those conditions.

Helm installs missing NGF extension CRDs initially; it **does not upgrade them on
controller upgrades**. Before changing NGF/Gateway API pins, reconcile both CRD
families deliberately, review stored versions/admission policy and verify existing
route/controller compatibility. Do not delete a CRD to force an upgrade.

## Application example: users own listener, routes and TLS

After controller readiness, a cluster administrator may create these objects in
one application namespace. This example is documentation, not automatically applied:

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: web
  namespace: application
spec:
  gatewayClassName: nginx
  listeners:
    - name: https
      hostname: app.example.invalid
      port: 443
      protocol: HTTPS
      tls:
        mode: Terminate
        certificateRefs:
          - kind: Secret
            name: web-tls
      allowedRoutes:
        namespaces:
          from: Same
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: web
  namespace: application
spec:
  parentRefs:
    - name: web
      sectionName: https
  hostnames: [app.example.invalid]
  rules:
    - backendRefs:
        - name: web
          port: 8080
```

The namespace, Service endpoints and `kubernetes.io/tls` Secret must already exist.
Do not place certificate private keys in Application/chart values. The controller's
internal Service is ClusterIP; a user Gateway creates the NGF data-plane
LoadBalancer (`externalTrafficPolicy: Local`). Its address comes from the platform's
load balancer on clusters with public addresses by default, otherwise from MetalLB.
No application Gateway, TLS issuer, DNS record or public listener is created at
addon installation. Same-namespace route attachment is intentional; broader
cross-namespace trust requires explicit Gateway API policy.

## TLS on the platform load balancer

If the generated Service gets a public address from the platform, the load balancer can end TLS
with a certificate from **Certificates** in the same project. NGINX Gateway Fabric copies
`spec.infrastructure.annotations` to the Service. It does **not** copy the Gateway's own
`metadata.annotations` there. Use this Gateway **instead of** the one above. Keep the HTTPRoute.

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: web
  namespace: application
spec:
  gatewayClassName: nginx
  infrastructure:
    annotations:
      proxcloud.io/lb-certificate: "<certificate-id>"
      proxcloud.io/lb-tls-ports: "443"
  listeners:
    - name: https
      port: 443
      protocol: HTTP
```

Clients use HTTPS. NGINX gets plain HTTP, so this listener has no `tls` block or `certificateRefs`.
A second HTTP listener on port 80 stays plain. The key never enters the cluster. Renewal needs no
Gateway change. For errors, inspect Events on the generated Service. Before removing the annotation,
move TLS to the Gateway or close the public port. A protocol 1 controller or a portal without project certificate support
ignores the annotation and passes traffic through without TLS. See [project certificates](managed-k8s.md#tls-from-a-project-certificate).

### Several hosts and paths on one public port

One Gateway serves several host names and paths on one address and one public port. The load balancer ends TLS and
selects the certificate by the name in the TLS handshake (SNI). NGINX Gateway Fabric selects the application by the
HTTPRoute: its host names, then the longest matching path prefix. The order of the rules does not matter.

You need:

- a cluster with dedicated workers whose public addresses come from the
  [platform's load balancer](managed-k8s.md#tls-from-a-project-certificate) in its default mode, with the protocol 2 controller,
  and a portal with project certificate support
- the NGINX Gateway Fabric addon, with `GatewayClass/nginx` `Accepted`
- two certificates of the cluster's project that are in service, one for each name
- the ClusterIP Services `api` (port 8080) and `web` (port 80) with ready endpoints, in the Gateway's namespace

```yaml
apiVersion: gateway.networking.k8s.io/v1
kind: Gateway
metadata:
  name: shop
  namespace: application
spec:
  gatewayClassName: nginx
  infrastructure:
    annotations:
      proxcloud.io/lb-certificate: "<shop-cert-id>,<assets-cert-id>"
      proxcloud.io/lb-tls-ports: "443"
  listeners:
    - name: site
      port: 443
      protocol: HTTP
---
apiVersion: gateway.networking.k8s.io/v1
kind: HTTPRoute
metadata:
  name: shop
  namespace: application
spec:
  parentRefs:
    - name: shop
      sectionName: site
  hostnames: [shop.example.org, assets.example.org]
  rules:
    - matches:
        - path:
            type: PathPrefix
            value: /api
      backendRefs:
        - name: api
          port: 8080
    - matches:
        - path:
            type: PathPrefix
            value: /
      backendRefs:
        - name: web
          port: 80
```

`/api` and `/api/x` go to `api`, `/apix` and everything else to `web`, on both names. Another Host gets a 404 from NGINX.
The first certificate also answers clients that send no name or an unknown one. To change the routing, edit the
HTTPRoute only: the address, the certificates and the Service stay.

Check the result:

- The Gateway is `Programmed`. The HTTPRoute is `Accepted` and its `ResolvedRefs` is true.
- The generated Service has both annotations, an address and no warning event.
- `curl --resolve shop.example.org:443:<address> https://shop.example.org/api` answers from `api`, with the certificate of that name.
  Use `--cacert` for a private authority, never `--insecure`.

Everybody who can write Gateways or Services in the cluster can serve any certificate of the cluster's project by its
id. The warning above holds here too: an older controller or portal ignores the annotations and sends port 443 to
NGINX in plain text. Check HTTPS before you point DNS at the address.

## Existing-cluster migration checklist

1. Inventory live IngressClasses/Ingress objects, annotations, rewrites, TCP/UDP
   listeners, certificates, DNS and assigned addresses; confirm owner and rollback.
2. Validate the target NGF/Standard feature support; not every ingress annotation
   has a Gateway API equivalent. Review listener routes and namespace trust.
3. Use a separate operator-approved staged plan with a test address/domain and
   explicit coexistence/traffic ownership outside the normal addon toggle path.
4. Validate TLS/SNI/redirects/headers/WebSocket/gRPC/session behavior, route status,
   healthy backend endpoints and rollback before a DNS/address cutover.
5. Remove legacy ingress only after explicit decommission acceptance. The normal
   create/edit/platform-update flows deliberately do not perform that cutover.

## Test and acceptance boundary

Native unit tests cover modern/legacy selection, chart pin and Kubernetes guards,
sparse-update preservation, unknown/malformed values, unchanged legacy release
identity and generated Standard schema hashes/sizes/tenant-scoped carriers. Helm
rendering is offline. These checks are not a live DNS/TLS/MetalLB/CAAPH convergence
or gateway traffic canary. Such acceptance requires an explicitly owned new tenant
fixture; existing clusters and forbidden network ranges remain untouched.
