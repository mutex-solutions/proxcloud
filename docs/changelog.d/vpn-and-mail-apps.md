### Added

- VPN apps (preview) for reaching selected project networks from off site. `vpn-tailscale` is one private router that joins your Tailscale tailnet, by sign-in, auth key or OAuth client secret. `vpn-headscale` runs its own control server, relay, dashboard and router on one server with a public address. It signs people in through Google, Microsoft, GitHub or an OpenID Connect provider, or through a local administrator alone. Operators enable each one separately in **System → Apps**; both are off by default, and turning an offer off leaves installed VPNs running. Headscale needs publicly trusted certificates from Let's Encrypt at the location.
- A VPN forwards only to the networks you choose and follows changes to their subnets. A network or subnet that a VPN uses cannot be removed, and a removed network is never replaced by another one with the same address range. The app page shows the ranges applied last, the approval of each route and, for Tailscale, the device and its key expiry.
- The server of a VPN allows power actions and reads only: no console, SSH keys, security groups, backups or disk changes.
- Mail apps ask the operator before they send mail directly. **System → Apps** lists these requests, where an operator can allow, refuse or take back direct sending and leave a note for the customer. Only an allowed gateway can reach internet hosts on TCP port 25; incoming mail does not wait for it. The app page checks the gateway's reverse name.
- The public addresses of a deleted mail app are held back until no DNS record points to them. They count towards the project's quota but are not billed, and an operator can free them early.
- Apps with several servers can use a Proxmox simple zone without DHCP. The portal places the servers on one node so that they can reach each other.
- The DNS tasks on the page of a running app follow the last check of each record. A record that you add at your DNS provider is ticked off without another run.

### Changed

- Installing an app takes the public addresses of all its servers at once. If the public network or the quota has too few, the install is refused before a server is ordered. The addresses are billed from the install on, and the quota page shows them under the app's name until its servers are built.
