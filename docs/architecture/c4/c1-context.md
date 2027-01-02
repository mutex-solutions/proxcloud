# C1: System context

ProxCloud is a multi-tenant private-cloud portal and billing system for Proxmox
VE. Tenants sign up, organize into organizations and projects, and provision
servers, networks, volumes, public IPs and buckets; ProxCloud meters that usage,
rates it against price plans, bills it and collects payment. Operators configure
providers, price plans and quotas.

Status legend and maintenance rule: [README.md](README.md).

```mermaid
flowchart LR
  classDef impl fill:#e6f4ea,stroke:#1e7e34,color:#0b3d1a
  classDef planned fill:#f2f2f2,stroke:#8a8a8a,stroke-dasharray:5 5,color:#555555

  tenant["Tenant user<br/>client console"]:::impl
  orgadmin["Tenant org admin<br/>members, roles, billing"]:::impl
  operator["Platform operator<br/>admin console and admin API"]:::impl
  agent["AI agent<br/>MCP client"]:::impl

  pc["ProxCloud<br/>portal, API, metering, billing"]:::impl

  subgraph ext["External systems"]
    pve["Proxmox VE cluster"]:::impl
    pvepeer["Second Proxmox VE cluster<br/>optional"]:::impl
    pbs["Configured shared backup store<br/>PVE / Proxmox Backup Server"]:::impl
    kc["Keycloak<br/>OIDC issuer"]:::impl
    idp["Tenant IdPs<br/>per-org SSO"]:::impl
    stripe["Stripe"]:::impl
    airwallex["Airwallex"]:::impl
    smtp["SMTP relay"]:::impl
    rgw["S3 store: Ceph RGW"]:::impl
    pdns["PowerDNS"]:::impl
    proof["Trusted fixed DNS recursors<br/>TXT ownership before new zone"]:::impl
    rustfs["S3 store: RustFS"]:::impl
    nas["TrueNAS NAS"]:::impl
    prom["Prometheus-compatible metrics"]:::impl
    scraper["Operator's Prometheus"]:::impl
    projectProm["Customer's Prometheus"]:::impl
    otlp["Operator's OTLP backend"]:::impl
    dns["DNS and ACME"]:::impl
    cfdns["Cloudflare DNS API"]:::impl
    dodns["DigitalOcean DNS API"]:::impl
    acmeca["Certificate authority (ACME)"]:::impl
    reg["Container registry<br/>ghcr.io"]:::impl
    upd["Update receiver<br/>newest version, counts installations"]:::impl
    pubreg["Public image registries<br/>docker.io, ghcr.io, quay.io"]:::impl
    github["GitHub.com<br/>customers' repositories"]:::impl
    models["Model vendors<br/>Anthropic, OpenAI, OpenRouter, DeepSeek"]:::impl
  end

  tenant -->|"HTTPS, OIDC"| pc
  orgadmin -->|"HTTPS, OIDC"| pc
  operator -->|"HTTPS, OIDC or SigV4"| pc
  agent -->|"MCP over HTTPS"| pc
  tenant -->|"HTTPS to sandbox ports, *.sandbox domain"| pc

  pc -->|"token validation, JWKS"| kc
  kc -->|"identity brokering"| idp
  kc -->|"password reset mail"| smtp
  pc -->|"REST :8006, API token"| pve
  pc -->|"REST :8006, separate API token"| pvepeer
  pve <-->|"WireGuard over UDP, when configured"| pvepeer
  pve -->|"vzdump / restore through configured storage"| pbs
  pc -->|"deposits, cards, collect"| stripe
  pc -->|"deposits, cards, collect"| airwallex
  pc -->|"transactional mail"| smtp
  pc -->|"RGW admin ops and S3"| rgw
  pc -->|"exact-owner TXT over TCP, BEFORE create"| proof
  pc -->|"zones and records (new zone requires one-use proof); connection test: API and SOA over TCP 53"| pdns
  pc -->|"sandbox wildcard record, RFC2136 DNS-01 (installer, cert-manager)"| pdns
  pc -->|"domains of a pasted token, one test record written and removed, the proofs of certificates"| cfdns
  pc -->|"project token, domain list and certificate TXT proofs"| dodns
  pc -->|"orders of certificates, when to renew, revocations"| acmeca
  pc -->|"wildcard certificate for the sandbox domain (cert-manager)"| dns
  pc -->|"admin API and S3"| rustfs
  pc -->|"WebSocket API: shares"| nas
  pve -->|"NFS, SMB, iSCSI"| nas
  pc -->|"PromQL traffic counters"| prom
  scraper -->|"private GET /metrics, bearer"| pc
  projectProm -->|"HTTPS, project token, states and load of one project"| pc
  pc -.->|"OTLP/HTTP traces, opt-in"| otlp
  dns -->|"hostnames and TLS"| pc
  reg -->|"images and charts"| pc
  pc -->|"once a day: random id, version, install method"| upd
  pc -->|"digest of a followed tag, anonymous (functions)"| pubreg
  pc -->|"repository choice, builds, runners; coding tasks: fetch in the sandbox, draft pull request by the portal"| github
  pc -->|"coding tasks: the agent in the sandbox, with the customer's API key"| models
```

## Actors

| Actor | Interaction with ProxCloud | Status |
|---|---|---|
| Tenant user | Uses the client console (`web/client`): servers, networks, security groups, volumes, public IPs, images, buckets, bills and payments. Signs in through Keycloak (OIDC, PKCE). | Implemented |
| Tenant user, per-org SSO login | Email-first login that redirects to the organization's own IdP through Keycloak. | Implemented |
| Tenant org admin | Manages organization members, custom roles, project members and invites, billing profiles. Members are matched by an IdP-verified email only. | Implemented |
| Tenant org admin, SSO self-service | Configures the organization's OIDC/SAML IdP, verified domains and group-to-role mapping. | Implemented |
| Platform operator | Uses the admin console (`web/admin`) and the admin routes under `/api/v1/admin/**`; automates through the public admin API `/admin-api/v1` (AWS SigV4 keys, or the admin-api realm on an issuer that gives its client a flow; the derived realms give it none). Configures Proxmox providers, flavors, price plans, quotas, integrations. | Implemented |
| Platform operator, installer | One-command install, add-node and upgrade of the whole stack. | Implemented |
| Tenant user, sandbox ports | Reaches a port inside a running sandbox at `https://<port>-<sandboxId>.<sandbox domain>`: the platform's entry appliance passes TCP 443 to `sandbox-proxy`, where TLS ends; a sandbox created with `allowPublicTraffic: false` wants its traffic token. | Implemented |
| AI agent | Calls `/mcp` with the client toolset (customer realm token or personal access key) or the admin toolset (admin realm token or SigV4 key). Tools dispatch in-process through the same router as the HTTP API. | Implemented |

## External systems

| System | Interaction | Status |
|---|---|---|
| Proxmox VE cluster(s) | REST API on `:8006` with a least-privilege API token (see [proxmox-permissions.md](../../proxmox-permissions.md)). ProxCloud drives pools, full clones, VM config, SDN zones/vnets/subnets, the cluster and VM firewall, storage and PCI (GPU) mappings, and reads tasks and cluster resources. | Implemented |
| Second Proxmox VE cluster | One portal manages each cluster separately. For [network connections between locations](../../cloud-integration.md#connections-between-networks), an operator sets up an optional WireGuard tunnel between the gateways; tenant packets do not traverse the portal. | Implemented; off by default |
| Configured shared backup store / PBS | PVE vzdump, owned archive listing and guarded restore/delete exist for a configured supported shared backup store. This does not install a PBS appliance, promise a backup schedule by default or prove every storage/restore combination. | Implemented; site configuration and acceptance required |
| Keycloak | OIDC issuer with one realm per audience (customer, admin, admin API). ProxCloud is a resource server: it validates bearer tokens against the realm JWKS and reads `sub`, `email`, `email_verified`, `azp`. The chart can bundle Keycloak or point at an external one. | Implemented |
| Tenant IdPs | Per-organization OIDC/SAML IdPs brokered through Keycloak. | Implemented |
| Stripe | Deposits, saved cards, off-session collect, refunds. | Implemented |
| Airwallex | Second card gateway, chosen per integration. Deposits and saved cards through the browser Elements SDK, off-session collect, refunds. | Implemented |
| Mail app software sources | The gateway downloads packages from the Proxmox repository. The mailbox VM pulls digest-pinned images from GitHub Container Registry and Docker Hub. Neither server is bundled with the portal. | Preview; opt-in |
| Internet mail servers and customer relay | Exchange mail with the project's gateway. The mailbox VM can instead submit outgoing mail to the customer's authenticated STARTTLS relay. | Preview; opt-in |
| SMTP relay | Bills, reminders, invites, suspension notices. Keycloak sends its password reset mail through the same relay (with per-org SSO on, the API sets it in the customer realm of the Keycloak ProxCloud installs). | Implemented |
| S3 store: Ceph RGW | Tenant buckets on sites with Ceph: RGW Admin Ops for per-project users, keys and quotas, S3 for bucket and object operations. | Implemented |
| S3 store: RustFS | Tenant buckets and internal backups on sites without Ceph. | Implemented |
| TrueNAS NAS | Capacity storage for Proxmox (NFS, SMB, iSCSI) and tenant file shares created through the TrueNAS WebSocket API. | Implemented (iSCSI not used) |
| Prometheus-compatible metrics | Optional per-provider source for per-VM network traffic counters, used to bill traffic. Proxmox providers default to their own public-NIC counters instead. | Implemented |
| Operator's Prometheus | Scrapes [operator metrics](../../monitoring.md#operator-metrics) from each API replica on its private listener with a dedicated bearer. The repository ships the scrape job, [alert rules](../../monitoring.md#alerts) and a Grafana dashboard for it; ProxCloud runs no Prometheus of its own. Independent of traffic billing. | Implemented; off by default |
| Customer's Prometheus | Scrapes [project metrics](../../api.md#project-metrics) over HTTPS with a project token. This free, optional read is separate from traffic billing. | Implemented; off by default |
| Operator's OTLP backend | Receives [traces](../../monitoring.md#traces) over HTTP/protobuf from API replicas for requests, provider calls and durable create attempts. | Implemented; off by default |
| DNS and ACME | Hostnames and TLS certificates for the portal, the API and Keycloak, provided by the hosting cluster (the chart renders the routes, not the certificates). The sandbox domain's wildcard certificate comes from an ACME CA through cert-manager on the services cluster (or a Secret the operator provides). | Implemented |
| PowerDNS Authoritative | Tenant DNS zones and records over its HTTP API, owned through the zone's account field. All writes to records go through one component that locks the zone (C3, "DNS names"). An operator's connection test also asks the provider's name servers for one zone's SOA over TCP 53. The sandbox domain's zone: installer stage 56 writes its wildcard record and a TSIG key that may update that zone alone, which cert-manager on the services cluster uses for the DNS-01 challenge (RFC2136). | Implemented |
| Cloudflare DNS API | `api.cloudflare.com`, a fixed address: with an API token of a project (or of the site) ProxCloud lists the domains the token sees, and on a check writes one TXT value at `_acme-challenge.<name>` and removes it by its record id. In a domain that a project connected, or that holds the site's own zone, it lists the records, adds some and deletes its own by their ids. It never replaces what stands at a name. Asked when somebody stores or checks a token, connects or edits such a domain, by the names engine for the records it looks after, by the services sync for the state of connected domains, and by the cleanup after a check that broke off, and for each order of a certificate: one TXT value per name, removed when the order ends. | Implemented |
| DigitalOcean DNS API | The portal sends a project's personal access token to a fixed endpoint over HTTPS. It lists domains and adds and removes TXT values for certificate checks, orders and renewals. The token can change records in every domain on the team. | Implemented (tested against a fake API only) |
| Certificate authority (ACME) | Let's Encrypt at `acme-v02.api.letsencrypt.org`, and one test authority the operator names; none after an install. ProxCloud has one account there per project, orders certificates with DNS-01 proofs, asks when they are to be renewed, and has the ones revoked whose key somebody else may have. | Implemented |
| DNS TXT verification | Per-org SSO uses `_proxcloud-challenge.<domain>`. New tenant zones independently require scoped `_proxcloud-ownership.<zone>` proof through fixed public TCP recursors (operator-only literal-IP trust overrides for controlled labs). No tenant-selected resolver or create-first self-vouch; conventional DNS trust, not DNSSEC. | Implemented |
| Container registry (ghcr.io) | CI has publication paths for six app images, built-in sandbox images and independently tagged Helm charts. Current public dev images do not imply any versioned chart/release or built-in image pin is available. The installer may mirror sandbox artifacts into its private registry; verify exact pins before deployment. | Implemented workflows; first versioned publication pending |
| Update receiver | A service of the project, `updates.mutex.solutions`, that its apps share. Its code is private and not in this repository. `publish-update.yml` tells it the version of a stable release, with GitHub's identity token. A release asks it once a day for the newest version, with a random installation id, the version and the install method; the project counts installations by it. A copy of the counted requests goes to PostHog (US cloud) under a hash of the id. On by default, the first time at the first start, and off by a switch or, before that start, by a setting. What it gets, does and keeps: [update-check.md](../../update-check.md). | Implemented here (`internal/updatecheck`); the service is a separate project |
| Public image registries (docker.io, ghcr.io, quay.io) | The job `functionFollow` reads the manifest digest of the tags that functions follow, with an anonymous token, from these three registries' fixed addresses only. | Implemented. Nothing is read until a member lets a function follow a tag |
| GitHub.com | Reached through GitHub Apps that the operator registers, one for each purpose: function builds, runners and coding tasks. For a [coding task](../../coding-tasks.md) the sandbox fetches one repository with a short-lived read-only token, and the portal alone writes: a new branch and a draft pull request, after a person sent back the digest of the change. | Implemented; each purpose is off until the operator switches it on |
| Model vendors (Anthropic, OpenAI, OpenRouter, DeepSeek) | The agent of a coding task calls its vendor from the customer's sandbox, with an API key that the customer stored. The portal itself calls no vendor, and the vendor bills the customer. | Implemented; off by default |
| VM template pipelines | OS cloud-image/Packer builds and Kubernetes node image-builder publish templates into PVE, not a public VM-file download service. Debian/Ubuntu build+smoke canaries passed; the new static NoCloud Kubernetes ISO path has only synthetic/config validation so far. | Implemented; Kubernetes runtime acceptance pending |
