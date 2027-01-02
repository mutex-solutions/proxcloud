## 2026-12-31: Platform hooks of apps

An app's capability now leads to a hook in Go (`cloud_app_hooks.go`). The check, the runner, the detail and the delete call it at fixed points. What a hook changes at the end of a run is stored by the run's last checkpoint. An app instance stays until the app's own hook has removed its records, and the instances of a deleted project stay until every hook has. The delivery of a renewed certificate calls no hook. The minute loop of `AppRunner` also makes the passes of the apps, so they need no worker of their own.

`vpn-networks` is granted to `vpn-tailscale` and `vpn-headscale` by name. `SetApps` registers one hook for each of the two, without contacting a provider. Neither needs the other. The catalog requires a complete hook, and so do the Tailscale runtime routes, which do not serve Headscale. The Headscale hook adds access rule states to the detail and hides the links until public DNS names the server alone. Only new orders depend on the operator's offer switch. `appGuard` allows only power actions and reads on the server of a VPN.

**Why:** The mail and VPN apps need rules and facts that a manifest cannot express and must not choose.

**Diagrams updated:** None.
