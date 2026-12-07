# ProxCloud

**Self-service cloud and usage billing for Proxmox VE.** Give teams or customers a web console and API to
create VMs, private networks and volumes on hardware you already operate. Set project access, quotas and
prices from a separate operator console. ProxCloud uses the Proxmox API; it does not replace Proxmox VE.

[Try it locally](#quick-start) · [Connect a cluster](docs/quickstart.md#a2-connect-an-existing-proxmox-cluster) ·
[Documentation](docs/README.md) · [Releases](https://github.com/mutex-solutions/proxcloud/releases/latest) ·
[Security](SECURITY.md)

![Tests on main](https://github.com/mutex-solutions/proxcloud/actions/workflows/test.yml/badge.svg?branch=main)

<p>
  <a href="docs/assets/proxcloud-tour.png"><img src="docs/assets/proxcloud-tour.png" width="800" alt="ProxCloud customer console with demo data"></a><br>
  <sub>Customer console with demo data. <a href="docs/assets/proxcloud-tour.gif">Watch the walkthrough.</a></sub>
</p>

## Who it is for

Small hosting providers, infrastructure teams and homelabs using **Proxmox VE 9.2 or newer**. If you
already manage every VM directly in Proxmox and do not need project self-service or billing, you may
not need another portal.

- **Customers** provision infrastructure within a project and see its usage and charges.
- **Operators** manage the catalog, access, quotas, pricing and invoices across projects.
- **Optional managed services** include [Kubernetes](docs/managed-k8s.md),
  [databases](docs/managed-dbaas.md), [sandboxes](docs/managed-sandbox.md) and
  [functions](docs/managed-functions.md). Check the notes for your release before offering a service.

## Quick start

**Try both consoles without Proxmox.** On a machine that others cannot reach, with Docker and Compose:

```sh
git clone https://github.com/mutex-solutions/proxcloud.git
cd proxcloud
docker compose up --build
```

Open the [customer console](http://localhost:8082) (`demo` / `demo`) or the
[operator console](http://localhost:8083) (`admin` / `admin`). Cloud resources need a registered provider.
This stack has fixed development credentials and publishes ports on the host; **do not expose it to a network**.
For a UI-only demo with sample resources, use [mock mode](docs/development.md#run-the-consoles-with-demo-data).

**Connect a real cluster.** Start with a [tagged release](https://github.com/mutex-solutions/proxcloud/releases/latest)
and the [deployment guide](docs/quickstart.md#f-production-on-one-host-with-docker-compose), not the demo stack.
See [all install options](docs/quickstart.md#1-choose-your-path) for other layouts. Review your price plan
before enabling scheduled sync and billing; the scheduler is off by default.

## Before you go live

- Read the release notes for **what was tested and what was not**. A stable tag is not production certification.
- Sandboxes are off by default. **Do not use `shared` sandbox placement for untrusted tenants.** It runs sandbox
  workers in the cluster that also hosts managed Kubernetes control planes and databases. For stronger separation,
  see [sandbox placement and its verification limits](docs/managed-services.md#sandboxes-on-the-platform).
- On stable v0.14, functions require `shared`. Their endpoints have no caller authentication or rate limit;
  do not expose the function proxy to the internet. See the [release limits](docs/releases/v0.14.1.md#known-issues).
- Review [Proxmox permissions](docs/proxmox-permissions.md) and [billing](docs/billing.md) before onboarding customers.
  To report a vulnerability, follow the [security policy](SECURITY.md).

## Stack and credits

ProxCloud uses Go and PostgreSQL for the API, metering and jobs; React and TypeScript for the consoles;
and Keycloak for bundled sign-in. See the [architecture](docs/architecture.md) and the
[managed-services component pins](deploy/platform/platform-bom.yaml).

Thanks to the maintainers of the projects we build on, including [Proxmox VE](https://www.proxmox.com/en/products/proxmox-virtual-environment/overview),
[Kamaji (CLASTIX)](https://github.com/clastix/kamaji), [Cluster API](https://cluster-api.sigs.k8s.io/),
[CAPMOX](https://github.com/ionos-cloud/cluster-api-provider-proxmox), [CloudNativePG](https://cloudnative-pg.io/),
[Keycloak](https://www.keycloak.org/), [gVisor](https://gvisor.dev/), [Cilium](https://cilium.io/),
and [MetalLB](https://metallb.io/).

[Development](docs/development.md) · [Contributing](CONTRIBUTING.md) · [Apache-2.0 license](LICENSE)
