## 2026-12-31: A replace of load balancer appliances keeps the address answering

**What changed:** `lbReplace` reads the pair first and destroys by `lbReplaceOrder` (not up first, the holder of the address last) instead of `lbPushOrder`. `lbMayDestroy` stops it before it takes away an appliance that serves while the other one is not up. `pveLBReplace` asks `lbCanBuild` before it starts. A pass that finds `replacing` on the row and the build lock free ends the replace (`lbEndReplace`), and the row keeps the reason in `replaceFault`.

**Why:** The order of config pushes puts an appliance without keepalived last, so a replace could destroy the only one that served. A mark left by a portal that stopped was never removed, and a flavor that was turned off cost the pair its standby.

**Diagrams updated:** none. The same component makes the same calls to Proxmox.
