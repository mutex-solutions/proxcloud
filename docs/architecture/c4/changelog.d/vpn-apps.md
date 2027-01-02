## 2026-12-31: Project VPN appliances (preview)

Tailscale and Headscale reuse the project app runner, ordinary VM metering, and the tenant SDN isolation boundary. The runner fences forwarding to selected network IDs, records the applied scope, and reconciles drift without following a reused CIDR. Headscale adds DNS-verified links and dedicated certificate delivery; Tailscale sign-in links remain transient. The two offers can be enabled independently.
