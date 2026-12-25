# Meet the ProxCloud Portal

ProxCloud is a self-service cloud console. From it you launch and run cloud infrastructure, watch what you're spending, and share the work with your team. This page is a quick orientation to how the portal is laid out before you dive into specific tasks.

The organizing idea is the **project**. Nearly everything you create — servers, disks, networks, buckets, bills — belongs to one project. When you sign in you land inside a project (or create one), and the sidebar exposes every resource and setting scoped to that project.

## Moving between projects and pages

- A **project switcher** sits at the top of the sidebar. Use it to jump between the projects you're a member of. Because resources, members, and billing are all per-project, switching changes the entire context around you.
- The **Dashboard** gives you a quick summary of the project you're in: how many resources you have and what happened recently.
- A **More** menu may surface extra links your cloud operator has published — support desks, status pages, and the like.

## The resource map

Everything the portal manages falls into a handful of groups. The table below is the map; the task guides go into each area in depth. An entry only shows up when your operator has enabled that service in your region and has not hidden it platform-wide.

| Group | Where in the sidebar | What it's for |
|-------|----------------------|---------------|
| Compute | Servers, Key pairs, Images | Run virtual machines, keep your SSH key pairs, and use or save machine images |
| Storage | Volumes, Object storage, S3 access keys, File shares, DNS | Add disks to your servers, keep S3 buckets and the keys that reach them, NFS/SMB file shares, and DNS zones, served here or kept at Cloudflare. A page your project's location does not serve is left out of the menu, and its address says so instead of opening. The **Create share** dialog warns when your servers' private networks cannot reach the file server |
| Network | Networks, Load balancers, Certificates, Security groups | Build private networks, spread traffic over servers, keep the TLS certificates your load balancers serve (uploaded, or got and renewed by the portal where your operator offers it), and firewall traffic |
| Platform | Kubernetes, Databases, Sandboxes, Functions, Container registry | Managed Kubernetes and database clusters, short-lived sandboxes for running code (with E2B API keys), functions that run your container image behind an HTTPS URL, and a private place for your container images, when your operator offers them |
| Billing | Billing — one page with the tabs Funds, Cards, History, Savings plans and Credits | Your balance and this month's spend, deposits, payment cards, committed-use discounts, invoices, and past bills |
| Organization | Billing, Members, Projects, Audit log, Roles, Single sign-on, Settings | The organization's billing, team membership, project administration, the activity trail, and your own identity provider |
| Account | Not in the sidebar: the menu under your email address, top right → **Account settings** | Your own profile and preferences |

## Where to head next

- Brand-new here? Go to [Signing In and Activating Billing](/docs/getting-started/account-setup). You need an active billing profile before the portal will let you build anything.
- Ready to build? [Launch Your First Server](/docs/getting-started/first-server) walks the whole flow end to end.
- Cutting the bill on steady workloads? See [Savings Plans](/docs/guides/savings-plans).
- Bringing in colleagues? [Teammates and Invitations](/docs/guides/team-members) covers it.
