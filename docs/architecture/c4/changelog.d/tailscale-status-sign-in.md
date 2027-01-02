## 2026-12-31: Tailscale status and sign-in

Project-scoped VPN routes call fixed commands only on the router with the app's recorded VM UUID. Replicas share a five-second typed status cache and sign-in intent under the existing app lock. The guest records account-change intent before logout. Sign-in links leave through the HTTPS sign-in response only and are never stored by the API.

**Why:** Interactive enrollment needs no pasted key and stays independent of installation and route approval.

**Diagrams updated:** None.
