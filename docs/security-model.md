# Security model

ProxCloud is a self-service layer over Proxmox VE. This page explains where isolation is enforced,
what the operator must configure, and when a shared sandbox cluster is the wrong choice. It is not
a security certification or a substitute for the evidence and known issues in your
[release notes](https://github.com/mutex-solutions/proxcloud/releases).
To report a vulnerability, follow the [security policy](../SECURITY.md).

## What separates projects

- **API access.** The consoles are two interfaces, not a security boundary. The API checks the
  caller's identity, organization and project membership, and permissions for the operation. A custom
  role's project permissions count only in the projects its holder is in; any other project answers as
  if it did not exist. The operator manages the underlying provider and is trusted. See [Authentication](auth.md) and
  [Tenant authorization boundaries](tenant-authorization-boundaries.md).
- **People who leave.** Deleting a user ends the personal keys, project tokens, sandbox keys and registry tokens that
  act as them, and a session token that has not expired is refused. What belongs to a project, such as service accounts,
  S3 keys and kubeconfigs, stays. Disabling an account or resetting its password in the identity provider does not end
  keys: use **End all keys** on the user's page. See
  [When a person is deleted, removed or disabled](auth.md#when-a-person-is-deleted-removed-or-disabled).
- **Workloads without a key.** When the operator switches on workload identity, the identity token of a pod or GitHub Actions workflow is the credential at `POST /api/v1/iam/token`. It must be meant for that rule alone. A refusal says nothing about the rule or the reason. A valid identity token can be exchanged again until it expires.
  - For pods, only the cluster named by the rule is asked to verify the token. Whoever may create pods in the rule's namespace can act as its service account, and cluster administrators can make such a token.
  - For GitHub Actions, the API verifies the token locally. API replicas need outbound HTTPS to `token.actions.githubusercontent.com` to fetch public signing keys from `/.well-known/jwks`; they do not send the identity token to GitHub. There is no request at startup. During a GitHub outage, known keys can still be used for up to 24 hours from the last successful fetch; a needed key that cannot be fetched returns `503`. This does not affect pod exchanges or tokens already issued. Protect the branch because anyone who can push to it can act as the service account. See [Workload identity](api.md#workload-identity).
- **Proxmox resources.** A project's VMs and templates are grouped in its Proxmox pool. The portal
  uses an operator-configured provider token rather than handing each customer a Proxmox login.
  For resources that Proxmox does not scope to pools, such as virtual networks and firewall groups,
  ProxCloud checks ownership itself. A pool is not a separate cluster or a storage boundary. Review
  [Proxmox token permissions](proxmox-permissions.md) and the [managed platform's security boundaries](managed-services.md#10-security-boundaries).
- **Inside a customer's server.** The provider token can run commands as root in any VM of a project's pool, through
  the guest agent. ProxCloud does so only in the VMs it runs itself (the appliances of load balancers) and in the
  server of an app, which a customer orders for the portal to install. An app's record names its server by project,
  VM number and SMBIOS UUID. Each is compared before every command, every file and every firewall change, with the UUID
  in effect and not one that waits for a restart, so a VM that got the number later is neither entered nor deleted. The
  delete leaves disks that the VM's configuration does not name, and backups of a VM with another UUID. What a
  script prints is kept sealed with the app and is in no log or error of the platform.
- **What an app's server reaches.** The VM firewall drops all outbound traffic of an app's server except DNS, the
  internet and what its app names. The internet leaves out the private ranges, the nodes' management networks and
  addresses, the configured blocked networks, the provider's address pool and TCP port 25. While a node does not report
  its networks, the rules stay as they are.
- **Mailbox isolation.** The [mail app](cloud-integration.md#mail-server) gives the first administrator
  password, session key, private DKIM key and any relay password only to the mailbox VM. Only the
  gateway gets a Proxmox subscription key. The gateway checks recipients before accepting mail;
  the mailbox sends suspicious mail to Junk instead of bouncing it to an unverified sender. Private
  TCP 25 goes from gateway to mailbox, TCP 26 in the other direction. The gateway also blocks access
  to its management port 8006. A customer relay must authenticate its name with STARTTLS before login.
- **Direct mail delivery.** Only the mail app's gateway can get an exception for outbound TCP port 25
  to the internet. It must use direct delivery and the operator must allow that VM's UUID. Using a relay
  closes the port but preserves the decision; a replacement gateway needs a new decision. Neither mail
  server accepts an added security group. The portal retries a pending firewall change every minute,
  even for a suspended project. Once applied, revocation blocks new connections; existing connections
  can finish. This restriction does not change outbound access for ordinary servers or Kubernetes workers.
- **Project traffic.** ProxCloud assigns non-overlapping private subnets and maintains Proxmox cluster
  firewall rules. The rules allow traffic between a project's own subnets, block cross-project
  traffic within the configured tenant range except for [agreed network connections](#connected-private-networks),
  and block access to management and configured blocked networks. Where Proxmox holds a subnet's gateway, that address belongs to the node: a project reaches
  DNS, DHCP and ping on its own gateways and no other port. An optional EVPN zone gives each project its own routing domain; **the firewall is still
  required**. Tenant-facing service endpoints and external routes must be configured separately.
  See [Tenant network isolation](architecture/c4/c4-code.md#c41-tenant-network-isolation) and
  [provider networking](cloud-integration.md#tenancy-the-pool-is-the-boundary-the-platform-db-decides-the-rest).
- **Networks with the customer's own gateway.** Off by default. When the operator allows them, a customer's server routes a
  private network, and the address filter on its private card is open. What then separates customers is a set of nftables
  rules that the operator installs **on every Proxmox node**, and on each node that joins later. Without them, such a gateway
  can open a way to another customer's servers. ProxCloud cannot check the rules from outside; the script has a `check` for
  each node. See [Networks with the customer's own gateway](cloud-integration.md#networks-with-the-customers-own-gateway).

- **Model keys of coding tasks.** Where [coding tasks](api.md#coding-tasks) are on, a project can store API keys of model
  vendors. They belong to the project: everyone with `project:cloud_resource:manage` in it can use one. No API returns a
  value, but a run has its key in its sandbox, where the people who manage the project can read it while the sandbox runs.
  The values, and the messages, answers and changes of the tasks, are in the portal's database, encrypted with its
  encryption key and bound to their row, so the operator, who has both, can read them. A task's title, the first 80
  characters of its first message's first line, is not encrypted. A key's value is in no log, audit
  row or job, and goes from the database when the key or the project is deleted; the key itself ends only at the vendor.
  The model key goes over exec stdin, not in the command line or sandbox configuration. Repository fetch uses a read-only
  token scoped to one repository and does not retain it for the run. The sandbox has no cloud management credentials or
  public ingress and uses the normal private-network isolation, but it can reach the internet. Code in the sandbox can
  send out the repository or key; use a restricted vendor key with a spending limit and review the saved change before
  publishing it.

- **Publishing a coding task.** Only the portal writes to GitHub, not the sandbox. A person with
  `project:cloud_resource:manage` must [submit the digest](api.md#coding-tasks) of the change they reviewed. It covers
  the repository ID, task, turn, base commit and exact patch bytes. The portal opens and verifies the saved change again,
  checks the project, caller and repository connection, and verifies that the person who connected GitHub can still push.
  Only after checking the patch against the base tree does it request write access to that repository. The write token
  stays in the portal. The new branch can trigger CI, even for a draft: review the code before submitting it. The portal
  never updates an existing branch or merges the change. It stores the submitted title in plain text and sends it to GitHub,
  not the task conversation. The audit event records task and repository IDs, digest and pull number, not the patch.

The Proxmox datacenter firewall must be on and all participating nodes must use the nftables firewall.
ProxCloud checks this at provider setup and on sync. A failure is an alert, not an automatic block
on tenant operations; a passing check does not test packet delivery. Verify the site's routes, allowed
endpoints and firewall behavior before opening access or after changing those controls.

Before starting a customer's gateway server, including after a restore or rollback, the portal checks and repairs
its firewall rules, its private address filter and that the firewall is on for each of its network cards. It refuses the
start if it cannot verify them.

Tenant Kubernetes workers are an exception to per-VM protection: they have no Proxmox VM
firewall or address filter unless the operator protects the cluster or turns on the provider's
worker firewall. See [Worker firewall](managed-k8s.md#worker-firewall).

## Connected private networks

Network peering is an opt-in firewall exception, not a merger of projects. A request fixes the sender's
network ID and IPv4 ranges. The receiver sees those ranges, the requesting network, project and
organization names where available, and the location. Acceptance binds both network IDs and the exact
ranges reviewed. A change to the requester's ranges requires a new request; an outdated view of the
receiver's ranges cannot be used to accept. The requester learns only the IDs they entered until the
receiver accepts. A response to a waiting request is not proof that the destination exists. A new
connection can be accepted in the same call within one project, or in a browser session that can manage
both projects. Tokens cannot use that shortcut across projects.

At one location the requester project's cluster rule allows forwarding between the two sets of agreed
ranges; between locations each cluster has an exception. These `FORWARD ACCEPT`s precede the applicable
cluster isolation and tunnel drops. The tunnel rules admit only WireGuard UDP from the remote gateway,
drop forwarding to or from the remote pool without an exception, and drop node input from the remote
pool. A peering adds no tenant `IN ACCEPT`, no transit, and no access to other networks. The datacenter
rules do not replace guest security groups. Node rules can run before cluster rules, and Proxmox accepts
established flows before those rules. The [node clean-up script](cloud-integration.md#leftover-snat-rules)
uses disabled end markers to close old flows that no active range rule still allows.

The portal can read the saved rules, firewall switches and backends, group references and node rules.
For a tunnel it also reads the saved and running fabric and the gateway's recent WireGuard handshake.
It cannot read the actual loaded firewall or tunnel guard table on a node, and a handshake does not
prove guest packet delivery. Operators must verify the runtime rules, rerun the current gateway
command to check the guard, and test the intended path. See the
[operator guide](cloud-integration.md#connections-between-networks).

WireGuard authenticates the gateway, not each workload. A compromised gateway can send with any source
address in its location's tenant pool. The other location still applies its own range and security group
rules: only its connected tenant networks are reachable over the tunnel, and traffic must match an
agreed source range to get through. Treat the remote gateway as trusted for source addresses in its pool.

## Public addresses after mail app removal

External DNS can keep directing mail to an address after the app is gone. To prevent a new tenant from
receiving that mail, the allocator keeps the exact released address out of the pool without keeping the
app, project, or organization alive. The release does not wait for DNS. The hold ends after 24 hours of
clear checks of the gateway, webmail, and current MX targets, or when an operator frees it. A DNS lookup
with no responding resolver interrupts the clear period. Before installation, the portal also checks for
existing MX targets and refuses to move their addresses as part of preparing the new app.

## Sandbox placement

This is separate from the provider's SDN isolation mode. The portal's managed platform starts with
sandboxes **off**. The operator must choose a placement; a preset can fill an enabled sandbox block
but does not turn it on. The portal displays a warning and asks for acknowledgement for `shared`.
A newly built sandbox provider registers disabled and must pass its release gates before it goes live.

| Placement | Trust boundary and intended use |
|---|---|
| `off` | No managed sandbox workers are provisioned. Leave sandboxes off if you cannot validate a suitable topology. |
| `shared` | Sandbox workers join the Kubernetes cluster that hosts managed Kubernetes control planes and databases. A gVisor escape can compromise a node inside that cluster. Its workload network and node credentials are part of the exposure; network policy does not contain a compromised worker. Use this layout only for trusted homelab or internal evaluation, not for untrusted tenants. |
| `separate` | Sandbox workers join a separate sandbox cluster; its control plane runs on the managed platform. This reduces exposure of the main platform but is not a dedicated cluster or node per tenant: sandboxes can still share the sandbox cluster. Validate the exact release's isolation and go-live checks before accepting outside tenants. |

The split installer has its own opt-in [sandbox cluster setup](managed-sandbox.md#1-the-sandbox-cluster-sb2a).
For the portal path, see [the placement and release gates](managed-services.md#sandboxes-on-the-platform).
The [v0.12.0 notes](releases/v0.12.0.md#what-a-shared-node-group-gives-up) explain the shared-worker risk;
the separate-layout drill reported there stopped before go-live and workload isolation validation.
Do not infer full acceptance of either layout from a successful install. In the stable v0.14 line,
managed functions require `shared`; keep them off for untrusted tenants.

## Quotas and noisy neighbors

ProxCloud checks [project compute and network quotas](architecture/c4/c4-code.md#c43-quota-enforcement)
against the request and recorded usage. Set explicit limits for the resources you sell: not every
compute quota is finite by default. [Sandbox quotas](managed-sandbox.md#33-quota-d10) include concurrent
sandboxes, vCPU, memory and GPU; Kubernetes namespace quotas backstop concurrent admissions.
[Functions](managed-functions.md#quota) have project and namespace limits too. CPU and memory limits
and [sandbox egress controls](managed-sandbox.md#10-abuse-controls-sb10) reduce contention and abuse,
but shared hosts still share storage, network and other capacity. Quotas do not guarantee performance
isolation or replace capacity planning.

All servers of a Proxmox node share its table of known connections (`nf_conntrack_max`). One server can fill it, and new
connections of other servers on that node then fail. A customer's own gateway can do this as any other server can. ProxCloud
sets no limit per server or network: this risk is accepted, so watch `nf_conntrack_count` on the nodes.

## Before accepting outside tenants

Use [Protect](managed-k8s.md#worker-firewall) on tenant Kubernetes clusters and verify that the
worker firewall and address filters are in place before accepting outside tenants. Repeat this
for each new tenant cluster while the provider's worker firewall switch is off.

Check operator credentials and roles, the live network rules, per-project quotas and capacity,
and the chosen sandbox placement. Review the release's test limits, and verify metering, your
price plans and a real invoice on the intended topology before charging customers. See
[Billing accuracy](billing-accuracy.md) for idle workloads, failed starts and reconciliation.
