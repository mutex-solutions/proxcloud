## 2026-12-31: CPU headroom for the platform control plane

**What changed:** The platform preflight in `internal/platformlife` reads the last hour of CPU use for the installation's control plane VMs with the same Proxmox client and CAPI token as for the `kamaji` group. High use warns but does not block a run. The presets, console, cluster chart and installer default to 4 cores for new control plane machines. Saved sizes and existing installer templates stay in effect.

**Why:** The platform API and controllers can run out of CPU on a two-core VM even when the host has spare capacity.

**Diagrams updated:** None. The components, connections and permissions are unchanged.
