## 2026-12-31: CPU and memory of servers in the project scrape

**What changed:** With project metrics on, the Proxmox state sampler keeps the CPU, memory and uptime of the running servers it proved in an unlogged table, `server_use`. The project scrape joins them with its server rows on provider, VM number and the VM's uuid.

**Why:** The sampler reads these figures each minute anyway, so they cost no call to Proxmox. They are saved once, after the heartbeats of all providers are written within 5 seconds and no later than 5 seconds before the next pass is due, so a slow, locked or missing table never reaches metering or billing.

**Diagrams updated:** none. The component tables of c3-components.md (C3c, C3d) and the route table of c2-containers.md changed.
