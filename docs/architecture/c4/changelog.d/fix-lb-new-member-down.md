## 2026-12-29: check new load balancer members before use

**What changed**
- On each appliance, `haproxyReloadState` adds new checked members to HAProxy's saved state as stopped if the pool retains an available member. It leaves the original snapshot for rollback. No change to the rendered configuration or guest agent calls.

**Why**
- A replacement worker can be Ready before its node port answers. HAProxy otherwise sends it traffic immediately, and the client waits for a connect timeout. The state file works on HAProxy 3.0 as well as 3.2.

**Diagrams updated:** none (the reload step is described in [c4-code.md](c4-code.md)).
