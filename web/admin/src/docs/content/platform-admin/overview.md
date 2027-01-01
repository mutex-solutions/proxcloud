# Running the Platform

The operator's job ends where yours begins. Once ProxCloud is installed, wired to your identity provider, and pointed at your Proxmox VE clusters, the raw platform is running — but it isn't yet a business. Turning it into one is the platform administrator's work: deciding what you sell, setting its price, controlling how customers get switched on, and making sure the money actually gets collected. Everything below happens in the admin console — the same interface serving these docs.

## A suggested order of setup

On a new install, start with [Platform setup](/docs/platform-admin/platform-setup): it connects the first Proxmox VE cluster, sets networks, storage and templates, applies a default catalog and goes live. After that, most deployments configure things in roughly this sequence. You can jump around, but pricing tends to come first because everything downstream depends on it.

1. **Pricing** — define your price plans and the resource types they charge for.
2. **Clouds** — register and tune your Proxmox VE clusters and S3 stores.
3. **Activation** — decide how a fresh sign-up becomes a usable account.
4. **Money automation** — invoicing, suspension of non-payers, and sign-up credits.
5. **Branding** — make the platform look like yours.

## Where things live in the console

### Money

Anything financial sits under the **System** group in the sidebar, spread across the **Price plans**, **Taxes**, **Savings plans**, and **Billing configuration** pages.

| What you're configuring | Console location | Guide |
|---|---|---|
| Price plans and their pricing rules | System → Price plans | [Price Plans](/docs/platform-admin/billing/price-plans) |
| The billable resource types and their attributes | Used while building rules | [Resource Types](/docs/platform-admin/billing/resource-types) |
| The platform currency | System → Billing configuration | [Currency](/docs/platform-admin/billing/currency) |
| Per-country tax rates | System → Taxes | [Tax Rates](/docs/platform-admin/billing/tax) |
| Invoice generation and gateways | System → Billing configuration, System → Integrations | [Invoicing](/docs/platform-admin/billing/invoicing) |
| Suspending accounts that stop paying | System → Billing configuration | [Automatic Suspension](/docs/platform-admin/billing/suspension) |
| Credit granted at sign-up | System → Billing configuration | [Sign-up Credits](/docs/platform-admin/billing/signup-credits) |
| Commitment-based discounts | System → Savings plans | [Savings Plans](/docs/platform-admin/billing/savings-plans) |

### Customers

How a new registration turns into an active, provisioned account is covered in [Account Activation](/docs/platform-admin/account-activation). Ongoing customer management happens under the **Client area** group: **Users**, **Organizations**, **Billing profiles**, **Validations**, and **Projects**.

Each project's detail page also carries a **public networks** allow-list. By default a project's servers can attach a public NIC to every public network (admin-designated bridge) its cloud provider declares. Restrict the list to a chosen subset when a customer should only get addresses from specific pools. The restriction is enforced when a public NIC is attached, and a network outside the list is rejected.

### Clouds

Your Proxmox VE clusters and other providers are managed from **System → Cloud providers**. That's where you register a cluster, shape its networks, storage profiles, templates and GPU mappings, and switch services (compute, networks, volumes, object storage, DNS, managed Kubernetes and databases, the container registry) on or off. DNS zones are served by your PowerDNS server, or stay at Cloudflare, where a customer connects a domain with a token of his own ([the provider for it](/docs/platform-admin/cloud/connect-a-cloud)). The container registry gives each project a private place for its images; [Managed services](/docs/platform-admin/managed-services) builds it. The Cloud Providers guides cover all of this.

### Maintenance jobs

ProxCloud does some upkeep of its own, whether the job scheduler is on or not. It charges nothing, and there is nothing to set up. For example, a load balancer that missed a customer's new certificate, because one of its VMs was off or ProxCloud restarted, is brought up to date within minutes.

For that it reloads the load balancer, and starts one of its VMs that is stopped, also one that you stopped on Proxmox. With high availability it then looks at the load balancer again every 20 seconds, up to six times, until both VMs are in order, and starts one again that is off. The periodic sync, every 15 minutes, does the same.

To start a restored database without new timed jobs, turn off both this and the job scheduler. Do that for an older copy: a load balancer that still waited for a new uploaded certificate then would get the certificate of the copy, also over a newer one. Compare the certificates before you turn it on again.

| Installed with | Off | On again |
|---|---|---|
| Docker Compose | `./proxcloud-up.sh install --no-scheduler --no-maintenance` | `./proxcloud-up.sh install --maintenance` |
| The Helm chart | `api.jobs.schedulerEnabled: false` and `api.jobs.maintenanceEnabled: false` | `api.jobs.maintenanceEnabled: true` |
| The installer | `jobs.scheduler_enabled: false` and `jobs.maintenance_enabled: false` | `jobs.maintenance_enabled: true` |

If the job scheduler was on before the restore, turn it on again too (`--scheduler`, `api.jobs.schedulerEnabled: true`, `jobs.scheduler_enabled: true`): without it nothing is charged on a timer. While maintenance is off, every page shows **Maintenance jobs are off** in red.

This is not a read-only start. Work that was already queued in the database, such as bills and server builds, goes on as soon as the API runs. To read the data before anything is written, keep the API stopped and query the database.

### Certificates from Let's Encrypt

Customers upload the certificates of their load balancers. You can also let them get certificates from Let's Encrypt through the portal, which then renews them, with the job scheduler off too:

| Installed with | Setting |
|---|---|
| Docker Compose | `CERTIFICATES_LETSENCRYPT=true` in `.env`, then `./proxcloud-up.sh install` |
| The Helm chart | `api.certificates.letsencrypt: true` |
| The installer | `certificates.letsencrypt: true` |

This accepts the subscriber agreement of Let's Encrypt, and the API has to reach `acme-v02.api.letsencrypt.org` and `api.cloudflare.com`. A customer proves a domain in one of these ways: it is a DNS zone of his project, on your PowerDNS server or at Cloudflare; he stores a Cloudflare API token; or, once you have set a [site zone](https://github.com/mutex-solutions/proxcloud/blob/main/docs/cloud-integration.md#domains-at-cloudflare), he adds one CNAME record at any DNS host. Set up a mail server too: the owners of a project are then told when a renewal fails or a certificate, an uploaded one as well, is about to end. The mail's text is the message template `certificate_alarm`.

The log of the API names the authority when it starts, and the button on a project's page **Certificates** then reads **New certificate**.

After a restore of a copy that is more than an hour old, or a stop of that length, the portal first asks the authority about each certificate it got before it brings it anywhere; an outdated one is renewed first, and one that the authority wants replaced at once, as it does with a revoked one, goes nowhere until the new one is there. While maintenance is off no certificate is renewed, and a load balancer that uses such a certificate takes no change.

A customer whose key leaked can have the portal revoke a certificate it got, on the page **Certificates**: the portal gets a new one, waits until every load balancer has it, for 24 hours at most, and then asks the authority to declare the old one invalid. The maintenance jobs do that, also after the certificate or the whole project was deleted. The audit trail has `REVOKE` for the request and for its end. Do not take an authority away while a revocation is open: nobody else can ask it. [How it goes](https://github.com/mutex-solutions/proxcloud/blob/main/docs/certificates.md#revoke). [All settings and limits](https://github.com/mutex-solutions/proxcloud/blob/main/docs/configuration.md#certificates-the-portal-gets).

### Look and settings

- **System → Platform** — general platform configuration. **Show the version to customers** decides whether signed-in customers see the installed ProxCloud version at the foot of their sidebar (on by default); your own console always shows it. **Update check** on the same page is the switch for the daily question to the ProxCloud project for the newest version. The portal asks when it first starts and then once a day, and the project counts installations by it. The page shows the last check, its result and the exact request ([every field](https://github.com/mutex-solutions/proxcloud/blob/main/docs/update-check.md)).
- **System → Flavors (Proxmox)** — the flavor catalog (vCPU, RAM, disk, optional GPU, storage profile and [network speed](/docs/platform-admin/cloud/network-speed)).
- **System → Instances** — the flavor tiers customers pick from.
- **System → Custom menu** — extra entries in the customer navigation.
- **System → Message templates** — the emails ProxCloud sends.
- **System → Admin permissions** — who may do what in this console: the operators with their roles, and custom roles. See [Operator roles](#operator-roles).
- **System → API keys** — keys for the signed Admin API. A key may do everything, so only an operator who holds every permission can create one.

### Operator roles

Everybody with an account in the operator sign-in server can sign in to this console. **System → Admin permissions → Operators** says what they may do there. An account that is not in the list holds every permission, so give a new colleague their role before you make their account.

| Role | What it may do |
|---|---|
| Super admin | Everything |
| Admin | Everything but changing the platform configuration, instance metadata, operator roles and organization SSO, and creating API keys |
| Support | Read most areas, and reset a customer's sign-in |
| Billing admin | Prices, bills, payments, credits and taxes, and read users and organizations |
| Viewer | Read most areas, change nothing |
| Your own | The permissions you pick on the tab **Roles** |

**Give a role** takes the e-mail address or the ID of the account in the sign-in server, not a username. Nobody changes their own role, or gives, changes or revokes one that holds more than their own. A change applies from the person's next request.

Keep one row per person. If the list has one for the account ID and one for the address, both stay and only one of them applies. Revoke both to end the person's access. A row for an account ID shows the person's address, but it gives nothing to another account with that address. Without a role of its own, that account is refused and appears in the list as revoked: give it a role there.

**Revoke access** leaves the person in the list with no access. When somebody leaves, also disable their account in the sign-in server and delete the API keys they had. If nobody is left who can manage roles, make a new account in the sign-in server, with an address that is not in the list, and sign in with it: it holds every permission. [All rules](https://github.com/mutex-solutions/proxcloud/blob/main/docs/auth.md#operator-roles).

An action your operator role does not allow is refused with the missing permission, your role and who can change it. Customers read the same about their projects and organizations. "Your access could not be checked right now" is no refusal: the operator list could not be read, and your role is as it was.

### If the console asks whether this is your account

Both consoles remember which account signed in last in a browser. When another one signs in, the console asks before it does anything: "You are now signed in as … Last time it was …"

- **It is your account**, for example because you have a second one, or because several people share the computer: press **Continue**. The browser remembers this account from then on.
- **It is not:** press **Sign out**, then delete the cookies of the host the message names, and of the domains above it, in this browser, and sign in again. A web page below the same domain, such as one in a customer's bucket, can have planted a cookie that signs you in to somebody else's account. See **Pages from buckets run without cookies** in [Managed services](/docs/platform-admin/managed-services).
