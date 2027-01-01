## 2026-12-31: Private network peering and site tunnels

**What changed:** C1 and C2 show the optional WireGuard path between Proxmox gateways, outside the portal.
C3 maps the peering store, tunnel orchestration and firewall reconciliation. C4 records rule precedence,
consent and withdrawal, and the local readback required before project teardown releases address ranges.

**Why:** Peering grants access to agreed network ranges without removing site isolation. Tunnel reachability,
firewall configuration and established-flow cleanup have different checks and must not be treated as one guarantee.

**Diagrams updated:** `c1-context.md`, `c2-containers.md` (C2b), `c3-components.md` (C3b),
`c4-code.md` (C4.1 and project teardown).
