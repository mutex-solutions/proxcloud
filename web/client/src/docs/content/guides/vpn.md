# VPN access to project networks

Under **Platform → Apps → VPN**, install a subnet router for off-site access to selected [project networks](/docs/guides/networks). Both options are preview. An operator can offer either one, both, or neither. The console shows why an option or location cannot be used. Switching VPN types requires a new install and reconnecting clients.

| Option | Who runs sign-in and coordination? | What ProxCloud bills |
|---|---|---|
| **Connect to Tailscale** (default when available) | Your Tailscale tailnet | One private VM (minimum 1 vCPU, 1 GiB RAM, 10 GiB disk), with no public address required |
| **Host it yourself (Headscale)** | Your project VM runs Headscale, a private administration dashboard and its own relay | One VM (minimum 2 vCPU, 2 GiB RAM, 20 GiB disk), one public IPv4 address and ordinary public traffic, including relay traffic |

There is no separate VPN, DNS orchestration or private VPN traffic fee. Tailscale and your identity provider may bill separately. Review the displayed price before installing.

## Choose networks

Choose the location, the private network to attach the VM to and the networks to advertise. The attachment is not automatically advertised. Targets must be in the same project, location and supported SDN zone. The form shows the IPv4 ranges. On a Simple zone only the attached network is allowed; the router can reach only workloads on its Proxmox node. Check the placement warning before installing. Headscale needs a network with addresses managed by the platform; Tailscale also works with Simple DHCP and NAT. Customer-gateway networks, peered or cross-zone networks, IPv6 and exit-node traffic are not supported.

The VPN VM source-NATs forwarded packets toward your project. Your servers see its private IP, not the remote client's IP. Their security groups still apply: allow the required ports from the VPN VM rather than opening them to all clients. VPN rules limit which routes can carry traffic, but your tailnet or Headscale policy still decides which people and devices may use them.

The portal checks selected networks for new subnets about once a minute. It updates a running VPN automatically but never starts or resumes a stopped or paused server to do so. The details page shows the ranges from the last successful run. A failed update can already have stopped traffic to removed ranges. If a network was removed while running an older version, the VPN skips it, even if another network now uses the same range. If none remain, forwarding stops. Select new targets in settings.

Open **Settings** to edit the selected networks before deleting a network or removing a subnet. You can edit them even if the operator has stopped offering new installs. The form lists private networks at the VPN's location; saving checks which targets the VPN can actually reach. Wait until the new selection has applied before trying removal again. If settings fail, the last applied selection still blocks removal. A VPN can forward at most 64 subnets in total, and the network it is attached to can have at most 64. The portal refuses a subnet above that: use another network, or remove one from the VPN's settings first. If installation reports that tenant network isolation is not enforced, ask your operator to fix it before retrying. If an installed VPN warns that firewall enforcement is degraded, stop it and ask your operator to restore enforcement before using it again.

## Connect to Tailscale

1. Choose **Sign in at Tailscale** and install. No key or pasted credential is needed. An installed router is not yet a joined or approved device.
2. On the details page, a project member with cloud resource **manage** can choose **Sign in at Tailscale** to open the official Tailscale page in a new tab. Allow pop-ups for the console if the tab does not open. Do not copy or share the temporary link. Sign in to the intended tailnet and complete any device approval required by that tailnet.
3. Approve the advertised routes in Tailscale, unless your tailnet already has a matching auto-approver rule. Check the details page for device state, each route's approval and key expiry. An approved route does not prove the tailnet ACL permits a connection. Use a real off-site client that accepts subnet routes (on Linux, enable `--accept-routes`).

To use a prepared account rule, merge the displayed rule into your tailnet policy before the first advertisement. If the rule or tag cannot be used, choose **Sign in without the prepared rule** and approve routes by hand. If the link expires, choose **Renew sign-in link**. If connected to the wrong account, choose **Use another account**, confirm the interruption, and sign in again. Remove the old device in Tailscale. Rebooting or changing routes does not normally require another sign-in.

For unattended enrollment use a non-reusable Tailscale auth key or an OAuth client secret with **Auth Keys: Write** restricted to `tag:proxcloud`. The OAuth client can enroll more devices until revoked. Account API keys are not accepted. The credential is write-only and consumed after the install attempt; if enrollment fails, check the device state and use interactive sign-in or retry with a fresh key. Review Tailscale's key expiry settings: tagged devices may show expiry disabled, while untagged devices can have an expiry date. Renew or re-authenticate in the tailnet as needed.

## Host it yourself (Headscale)

Installing this VPN, changing its settings and repairing it need the cloud resource **api_access** permission as well as **manage**. Choose a DNS-only name for the public address. For **None**, you can use a name supplied by the cloud when available. With an external provider, use your own hostname. Under **Redirect address** the form shows the exact callback to register at the provider before you install: `https://<hostname>/dex/callback`. If you choose another provider in the form, enter its client ID and secret again. Set the DNS-only A record as directed; a proxied or conflicting record is not a safe login address. The **Dashboard** and **Connect** links remain hidden until the name resolves only to the VPN VM. The portal checks the name again each time you open one of them, and hides both if the check fails. They come back by themselves when the record is right. The app page also shows whether each network has an access rule. A missing rule does not hide the links: add it in the Dashboard.

| Sign-in | What to configure |
|---|---|
| **None** | Use the generated local administrator to open the Dashboard, then create individual enrollment keys for devices. |
| **Google** | Register an OAuth web client. Add the displayed callback and restrict approved emails or the exact email domain; set the Workspace hosted domain if needed. |
| **Microsoft** | Register a web client in the specific Entra tenant. Enter its tenant ID, enable **Assignment required**, assign only named tenant members (no guests), and list their exact UPNs. Domain-only access is not supported. |
| **GitHub** | Register an OAuth app and use the displayed callback. List the primary email of each GitHub account, which must be verified. Optionally restrict sign-in to one organization. |
| **OIDC** | Register a confidential client at an issuer with a public IPv4 address, HTTPS on port 443 and a trusted certificate. The provider must report the email as verified. Enter the exact allowlist or domain. |

**Show** under **Logins** reveals the generated local administrator; **Show log** reveals sanitized install stages. Both require cloud resource **api_access**. The local administrator is the only initial Dashboard Owner. Selecting an external identity provider changes VPN enrollment, not Dashboard sign-in. Do not share the administrator login or enrollment keys. To replace the password, open **Settings**, choose **Make a new administrator password** and save. Show the new one when the change has finished. The Owner stays the same account.

Open the **Connect** guide from the app and verify an off-site client can reach an allowed server. Remove a user from the app's allowlist to revoke that user's external sign-in devices; removing the user only at their identity provider does not immediately disconnect existing devices. They stay connected until their sign-in expires (90 days unless you change it). A change of the Google hosted domain or GitHub organization also applies only to new sign-ins. Manually enrolled and tagged devices must be revoked separately in the Dashboard. If the app cannot confirm revocation, it stops forwarding rather than leaving the old access open.

The first access rules let every enrolled device reach the selected networks, and follow your network selection. Once you edit the rules in the Dashboard, the app never overwrites them: add a rule yourself when you select another network. The app page marks a network that no rule allows.

## Stop or remove the VPN

Use the app page to change settings, retry a failure or delete the VPN. The underlying VM supports ordinary power actions, not direct identity or network changes, console access, backups, snapshots, restores, cloning or Protection. This preview uses one VM with no high availability, app backup, automatic replacement or Headscale stack upgrade. If the VM is lost, delete the VPN and install it again. A lost Headscale VM means enrolling devices again and recreating their policy.

Deleting a VPN immediately ends access through it and removes its portal-managed VM, disk, addresses and managed DNS and certificate use. It does not remove external tailnet devices or OAuth credentials, identity-provider registrations, or DNS records you manage outside the portal. Revoke or remove those yourself. If the portal cannot release a managed name yet, restore DNS access and retry deletion before its public address can be reused.
