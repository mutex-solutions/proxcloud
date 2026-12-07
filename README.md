<div align="center">

# ProxCloud

**Multi-tenant cloud billing & self-service private-cloud portal for Proxmox VE**

<p>
  <img alt="GitHub commit activity" src="https://img.shields.io/github/commit-activity/m/mutex-solutions/proxcloud"/>
  <img alt="GitHub last commit" src="https://img.shields.io/github/last-commit/mutex-solutions/proxcloud"/>
  <img alt="GitHub contributors" src="https://img.shields.io/github/contributors/mutex-solutions/proxcloud"/>
  <img alt="GitHub closed issues" src="https://img.shields.io/github/issues-closed/mutex-solutions/proxcloud"/>
  <img alt="License: Apache 2.0" src="https://img.shields.io/github/license/mutex-solutions/proxcloud"/>
</p>

<p>
  <a href="https://github.com/mutex-solutions/proxcloud/actions/workflows/test.yml"><img alt="test" src="https://github.com/mutex-solutions/proxcloud/actions/workflows/test.yml/badge.svg?branch=main"/></a>
  <a href="https://github.com/mutex-solutions/proxcloud/actions/workflows/docker.yml"><img alt="docker" src="https://github.com/mutex-solutions/proxcloud/actions/workflows/docker.yml/badge.svg?branch=main"/></a>
  <a href="https://github.com/mutex-solutions/proxcloud/actions/workflows/helm.yml"><img alt="helm" src="https://github.com/mutex-solutions/proxcloud/actions/workflows/helm.yml/badge.svg?branch=main"/></a>
</p>

<p>
  <a href="#-quick-start"><b>Quick start</b></a>
  · <a href="https://github.com/mutex-solutions/proxcloud/releases">Release notes</a>
  · <a href="docs/README.md">Docs</a>
  · <a href="https://github.com/mutex-solutions/proxcloud/issues">Issues</a>
  · <a href="SECURITY.md">Security</a>
</p>

</div>

ProxCloud turns a Proxmox VE cluster into a cloud with tenants. Customers sign up, create servers, networks,
volumes and managed services from a web console or the API, and are billed for what they use. Operators set
up the cluster, the catalog and the prices from a second console. ProxCloud sits beside Proxmox VE and drives
it over the Proxmox REST API with an API token; it does not replace the Proxmox web UI or its clustering.

It is for people who run Proxmox VE 9.2 or newer and want to give other people self-service access with
quotas, metering and invoices: a small hosting provider, a team that shares one cluster, or a homelab that
wants a cloud console and API on its own hardware.

**Status:** young project, first commit in October 2026. Latest release:
[v0.14.2](https://github.com/mutex-solutions/proxcloud/releases/tag/v0.14.2). Each release's notes say what
ran on the project's lab of three Proxmox VE 9.2 nodes and what did not; nothing here is certified for
production. Stable is not full acceptance: live installer and split/managed-service acceptance have not been
performed, the scheduler is off by default, production mail delivery and saved sandbox lifecycle remain held,
and portal template updates are off by default and not lab-verified. Read the notes of the release you install.

<p align="center">
  <picture>
    <source media="(prefers-reduced-motion: reduce)" srcset="docs/assets/proxcloud-tour.png">
    <img src="docs/assets/proxcloud-tour.gif" width="800" alt="Tour of the customer console: a server is created, then the Kubernetes, Functions and Billing pages are opened">
  </picture>
  <br>
  <sub>The customer console in mock mode, recorded on <code>v0.13.0</code>. Every name, address and amount
  is demo data from the repository; no Proxmox site was involved.
  <a href="docs/assets/proxcloud-tour.png">Still image</a>.</sub>
</p>

## Contents

- [Features](#-features)
- [Quick start](#-quick-start)
- [Known limits](#-known-limits)
- [Architecture overview](#-architecture-overview)
- [Repository layout](#-repository-layout)
- [Tech stack](#-tech-stack)
- [Documentation](#-documentation)
- [Build & test](#-build--test)
- [Contributing](#-contributing)
- [License](#-license)

## ✨ Features

The status column comes from the release notes ([docs/releases](docs/releases/)) and the guides they link.
"Lab" is the project's lab of three Proxmox VE 9.2 nodes.

| Feature | What it does | Status |
|---|---|---|
| Self-service compute | Servers (VMs), volumes, snapshots, SDN networks, security groups, public IPs and keypairs, on one or more Proxmox VE clusters | Released. Server creates verified on the lab (`v0.13.0-rc.2`); security group limits, rules by group and the outbound filter per server verified on the lab (`v0.14.0-rc.1`); the Platform setup wizard and a tenant server ran end to end there on `v0.7.0-rc.1` |
| Organizations and access | Organizations, projects, per-project roles, project invitations; sign-in through Keycloak or any OpenID Connect provider | Released. Access by organization membership verified on the lab (`v0.13.0-rc.2`). Sign-in through an external identity provider is not verified |
| Usage billing | Metered usage rated against price plans; bills, credits, savings plans, promotions, taxes; card payments through Stripe or Airwallex, and bank transfers | Released. Bills were right to the cent on the lab (`v0.13.0-rc.2`). A real invoice through a payment provider is not verified |
| S3 object storage | Buckets and access keys on Ceph RGW | Released, optional. No lab result in the release notes |
| Load balancers | HAProxy appliances, alone or as a keepalived pair; TCP, UDP, TLS, HTTP and HTTPS listeners | Released. Pairs since `v0.11.0`; UDP, TLS and HTTPS since `v0.11.1`, after its five lab drills. A UDP pair's filter reload lost no datagram on the lab (`v0.14.1-rc.1`). UDP only on a pair |
| Managed Kubernetes | Kamaji control planes as pods, workers through Cluster API (CAPMOX), Cilium, MetalLB; a LoadBalancer controller that reads `proxcloud.io/lb-*` annotations | Released. Create, scale-out, a tenant LoadBalancer and delete verified on the lab; a removed or moved node group's workers verified there on `v0.14.1-rc.1`. No autoscaling or GPU node groups |
| Managed databases | PostgreSQL, MySQL, MariaDB, Valkey, FerretDB, OpenSearch and Kafka, from one chart | Released. One database was created on the lab (`v0.9.0-rc.2`); the engines one by one are not verified |
| Sandboxes | gVisor sandboxes with an E2B-compatible API ([what works](docs/e2b-compat.md)) | Released in `v0.12.0`. Placement `shared` verified on the lab; E2B Python SDK 2.63.0 passed its suite 24 of 24. Outbound rules from the console and the native API verified on the lab (`v0.14.0-rc.1`). Placement `separate` not verified. Pause, resume and fork are held |
| Serverless functions | A container image runs as gVisor pods behind an internal HTTPS address; scale to zero, wake on request, roll back, secrets, logs; billed per minute while running | New in `v0.13.0`, off until the operator switches it on. Ran on the lab on the release candidates; what was not run is in the [v0.13.0 notes](https://github.com/mutex-solutions/proxcloud/releases/tag/v0.13.0). Placement `shared` and internal endpoints only |
| MCP server | A Model Context Protocol endpoint, with the same authentication and permissions as a user or operator | Released. An MCP SDK client connected through the Compose site's Traefik on the lab (`v0.14.1-rc.1`) |

Managed Kubernetes, databases, sandboxes and functions run on a platform cluster that the operator console
builds on your Proxmox VE cluster ([managed-services.md](docs/managed-services.md)).

## 🚀 Quick start

There is no hosted demo. Two ways to look at it on a laptop, then the path to a real site.

### Laptop: the consoles with demo data

Both consoles run in the browser with built-in demo data: no API, no database, no Proxmox. Use Node.js 24, the
version CI runs (22.12 or later also works).

```sh
git clone https://github.com/mutex-solutions/proxcloud.git
cd proxcloud/web/client
npm ci
npm run dev:mock      # customer console on http://localhost:5273
```

The operator console, from the repository root: `cd web/admin && npm ci && npm run dev:mock`
(http://localhost:5274). State is kept in
memory and a reload resets it. Details: [web/client/src/mocks/README.md](web/client/src/mocks/README.md).

### Laptop: the full stack, no Proxmox

From the repository root, with Docker and Compose:

```sh
docker compose up --build
```

Customer console `http://localhost:8082` (`demo` / `demo`), operator console `http://localhost:8083`
(`admin` / `admin`). It builds from source, and cloud pages stay empty until a Proxmox provider is registered.
The credentials are fixed development ones: never expose this stack.
Guide: [quickstart A](docs/quickstart.md#a-laptop-docker-compose).

### A real site: Proxmox VE 9.2 or newer

You need a Linux x86-64 host for the portal, used for nothing else, with Docker Engine 20.10+ and the Compose
plugin v2+, ports 80 and 443, four DNS names for it (`app.`, `admin.`, `api.` and `id.` under your domain),
and outbound access to ghcr.io, quay.io and Docker Hub.

1. **Install the portal** with one command. It asks for the TLS mode (`acme-http`, `acme-dns-cloudflare` or
   `internal`), the domain and the first operator's email (and a Let's Encrypt email in the `acme-*` modes),
   generates every secret and prints the URLs.

   ```sh
   git clone https://github.com/mutex-solutions/proxcloud.git
   cd proxcloud
   git checkout v0.14.2
   cd deploy/compose
   ./proxcloud-up.sh
   ```

   Back up `deploy/compose/.env` off the host: its encryption key cannot be recovered.

2. **Connect Proxmox VE** in the operator console, System → Platform setup. The wizard has seven steps: run
   the generated script as root on one Proxmox node and turn on the datacenter and nftables firewalls, connect
   with the token, choose the network, then the storage, publish OS templates, set the catalog and prices, go live
   ([quickstart A2](docs/quickstart.md#a2-connect-an-existing-proxmox-cluster)). OS templates come either
   from [images/build.py](images/README.md) or from an import in the console, which needs
   `./proxcloud-up.sh install --template-updates` and a GitHub token.

3. **Turn on the job scheduler** once the prices are the ones you want invoiced:
   `./proxcloud-up.sh install --scheduler`. Until then nothing is synchronised or charged on a timer.

4. **Optional: managed services.** `./proxcloud-up.sh install --managed-services`, then System → Managed
   services in the operator console. The smallest layout is five VMs of 2 cores and 4 GiB each
   ([managed-services.md](docs/managed-services.md)).

Operator guide for this path (TLS modes, backup, restore, upgrade): [deploy/compose/README.md](deploy/compose/README.md).

Other ways to install:

| You want to | Run | Guide |
|---|---|---|
| Evaluate on one Proxmox node, with the Ansible installer | `make install`, with `mgmt.placement: pve-vm` and `network.kind: simple` | [B](docs/quickstart.md#b-one-proxmox-node-evaluation) |
| A site with one management host | `make install`, `allinone` | [C](docs/quickstart.md#c-production-one-management-host-allinone) |
| Managed Kubernetes, databases and sandboxes from the installer | `make install` with `mode: split` | [D](docs/quickstart.md#d-managed-kubernetes-databases-and-sandboxes-split) |
| The portal only, on your Kubernetes | `helm install` | [E](docs/quickstart.md#e-install-on-kubernetes-with-helm) |

Every installer stage and option: [docs/install.md](docs/install.md). Chart values:
[deploy/charts/proxcloud/README.md](deploy/charts/proxcloud/README.md).

## 🧱 Known limits

What a homelab or small site meets first. The full lists are under "Not verified" and "Known issues" in each
release's notes.

- **Proxmox VE 9.2 is the minimum.** It is a minimum, not a tested promise for every later version.
  Proxmox VE 8 is not supported.
- **The portal needs four DNS names and a TLS mode before the first login.** With TLS mode `internal`
  every client must trust the site's CA (`portal-ca.crt`) once.
- **The job scheduler is off after a plain install.** Nothing syncs or charges on a timer, and no project
  can be deleted, until `--scheduler`. Prices are placeholders until you change them.
- **One host, one database.** No high availability for the portal (one API container, not tested with
  more than one), no mail until you add an SMTP integration, no object storage, no monitoring, no off-host
  backup.
- **Managed services need room.** At least five VMs (10 cores and 20 GiB configured), several GiB of memory
  beyond that, and a GitHub token integration to download the node images.
- **A tenant Kubernetes cluster needs a network zone without DHCP.** The default `simple` zone that
  ProxCloud creates has DHCP.
- **Small sandbox machines fill up fast.** A machine of 2 cores holds one sandbox of 1 vCPU; the
  `code-interpreter-v1` and `mcp-gateway` templates need 2 vCPU.
- **Placement `shared` is for one operator with no outside tenants.** Code that escapes gVisor in a
  sandbox or a function is root on a machine of the platform cluster, beside every tenant's control plane
  and database.
- **Function endpoints have no caller authentication and no rate limit.** Do not forward port 443 from
  the internet to the sandbox proxy address of a platform that offers functions. A cold start from zero
  took p50 4.8 s and p95 6.4 s on the lab with the image on the machine, and the image is pulled on every start.
- **Not run on the lab:** the Homelab preset as an install and a one-node site have no lab result in the
  release notes. Template updates in the operator console are off by default and not lab-verified.
- **Open advisories** in pinned images, and the scan exceptions that cover them, are listed under Known
  issues in each release's notes.

## 🧭 Architecture overview

```mermaid
flowchart LR
  subgraph clients["Browsers and agents"]
    C["web/client<br/>Customer console"]
    A["web/admin<br/>Operator console"]
    G["AI agents<br/>MCP"]
    M["Automation<br/>SigV4"]
  end
  C -->|"/api/v1"| API
  A -->|"/api/v1/admin"| API
  G -->|"/mcp"| API
  M -->|"/admin-api/v1"| API
  API["ProxCloud API<br/>Go, chi router"]
  API --> DB[("PostgreSQL")]
  API --> JOBS["Bounded durable workers<br/>PostgreSQL primary"]
  JOBS --> DB
  API --> KC["Keycloak / OIDC"]
  API -->|"REST :8006, API token"| PVE["Proxmox VE cluster(s)<br/>API, SDN, firewall, storage"]
  API -->|"RGW Admin Ops and S3"| RGW["Ceph S3 (RGW)<br/>object storage"]
```

Full context and container views: [C1 context](docs/architecture/c4/c1-context.md)
and [C2 containers](docs/architecture/c4/c2-containers.md).

- **Customer console** (`web/client`): self-service cloud and billing for end users.
- **Operator console** (`web/admin`): Proxmox setup, managed services, pricing, invoicing and accounts.
- **API** (Go): one process serving the customer API, the SigV4-signed operator API and an MCP endpoint
  on port `8080`, with bounded PostgreSQL durable workers and, when switched on, the job scheduler (billing,
  sync, metrics). A management port (`8081`) serves health. No RabbitMQ is required; existing deployments
  from before the PostgreSQL job engine follow the
  [drain/reconcile and retain cutover runbook](docs/postgres-jobs-migration.md) before upgrading.

## 📂 Repository layout

<details>
<summary>Expand the full path-by-path map</summary>

| Path | Contents |
|------|----------|
| `cmd/api` | Service entrypoint — HTTP servers + background jobs |
| `internal/platform` | Business domains: `account`, `org`, `project`, `billing`, `payment`, `pricing`, `catalog`, `order`, `promotion`, `rbac`, `admin`, `adminapi`, `mcp`, `scheduler`, … |
| `internal/cloud` | Proxmox VE client and services (`pve`), resource cache and sync, Ceph RGW object store, usage metrics, managed K8s/DBaaS, cloud→billing bridge |
| `internal/{config,server,oidc,pgdoc,health}` | Wiring: config, HTTP server, auth, Postgres store, health |
| `pkg` | Reusable libraries: `auth`, `httpx`, `money`, `textcrypt`, `audit` |
| `deploy` | `Dockerfile`, Helm chart (`chart`), seed data |
| `installer` | One-shot installer (Ansible): `make install` and the day-2 targets |
| `images` | OS template pipeline (Packer) |
| `web/client` | Customer console (React SPA) |
| `web/admin` | Operator console (React SPA) |
| `test/integration` | Integration tests (build tag `integration`; the real-guest load balancer tests also `guest`) |

</details>

## 🧰 Tech stack

- **Backend** — Go 1.26+ minimum; [supported build/test target Go 1.27.4](docs/supported-go-build-baseline.md) (fresh validation pending), [chi](https://github.com/go-chi/chi) router, PostgreSQL (jsonb document store and durable jobs via [pgx](https://github.com/jackc/pgx)), a Proxmox VE REST client (`internal/cloud/pve`), aws-sdk-go-v2 for S3, Stripe, the [MCP Go SDK](https://github.com/modelcontextprotocol/go-sdk), and [koanf](https://github.com/knadh/koanf) config (env + `application.yml`).
- **Frontends** — React 19 + Vite + TypeScript, Tailwind CSS v4, shadcn/ui + Radix, TanStack Query, and `react-oidc-context` (authorization-code + PKCE).
- **Identity** — Keycloak or any OIDC provider.
- **Managed services** build on k3s, ArgoCD, cert-manager, Cluster API, CAPMOX, Kamaji, Cilium, MetalLB, CloudNativePG, proxmox-csi and gVisor ([platform BOM](deploy/platform/platform-bom.yaml)); load balancers are HAProxy and keepalived appliances.

## 📚 Documentation

- **Release notes:** the [Releases page](https://github.com/mutex-solutions/proxcloud/releases), the same
  notes as Markdown in [docs/releases](docs/releases/), and the [changelog](CHANGELOG.md). Each release lists
  what was verified on the lab, what was not, and its known issues.
- **Installing and running:** [quick start](docs/quickstart.md), [installer](docs/install.md),
  [Docker Compose host](deploy/compose/README.md), [Helm chart](deploy/charts/proxcloud/README.md),
  [Proxmox permissions](docs/proxmox-permissions.md), [current support and release readiness](docs/release-readiness.md).
- **Managed services:** [platform](docs/managed-services.md), [Kubernetes](docs/managed-k8s.md),
  [databases](docs/managed-dbaas.md), [sandboxes](docs/managed-sandbox.md),
  [E2B compatibility](docs/e2b-compat.md), [functions](docs/managed-functions.md).
- **Engineering** (start at the [docs index](docs/README.md)): [architecture](docs/architecture.md),
  [data model](docs/data-model.md), [authentication](docs/auth.md), [API overview](docs/api.md),
  [billing](docs/billing.md), [cloud integration](docs/cloud-integration.md),
  [jobs and scheduling](docs/jobs-scheduling.md), [configuration](docs/configuration.md),
  [development](docs/development.md), [testing](docs/testing.md), [glossary](docs/glossary.md),
  [decision records](docs/adr/).

**User manuals** ship inside the apps, served at `/docs` in each console (source under
`web/client/src/docs/content` and `web/admin/src/docs/content`): the customer manual, operator manual,
administrator manual, and the interactive Admin API + MCP reference.

## 🧪 Build & test

<details>
<summary>Backend, frontend, and image build commands</summary>

```sh
make build             # go build ./...
make vet               # go vet ./...
make test              # go test ./...
make test-integration  # integration tests (needs Docker — throwaway Postgres via testcontainers)
make binary            # static api binary -> bin/proxcloud-api
make image             # build the api container image
```

Frontends:

```sh
cd web/client   # or web/admin; use Node.js 24 as in hosted CI
npm ci
npm run dev     # Vite dev server
npm run build   # type-check + production build
npm run lint    # oxlint
```

CI builds five container images: `proxcloud-api`, `proxcloud-web`,
`proxcloud-admin`, `proxcloud-sandbox-proxy`, and `proxcloud-sandbox-runtime`.
Image-relevant pushes to `main` publish `dev-<short-sha>` tags; pull requests build
without pushing. A `v*` tag publishes exact image tags and the app Helm chart in
separate workflows. The managed Kubernetes and database charts have independent
release tags; merging to `main` does **not** publish an OCI chart or deploy a site.
See [build and release operations](docs/ci-release.md) for current triggers, release
limitations, required permissions and release verification.

</details>

## 🤝 Contributing

Issues and pull requests are welcome — please read [`CONTRIBUTING.md`](CONTRIBUTING.md)
and our [Code of Conduct](CODE_OF_CONDUCT.md). To report a security issue, see
[`SECURITY.md`](SECURITY.md).

## 📄 License

ProxCloud is licensed under the **Apache License, Version 2.0**
(Apache-2.0). See [`LICENSE`](LICENSE).
