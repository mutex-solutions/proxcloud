## 2026-12-31: platform chart pins for sandbox 0.3.3 and registry 0.3.2

**What changed**
- The platform BOM pins sandbox chart 0.3.3 and registry chart 0.3.2. The upgrade replaces the `node-setup` pods and the replicas of sandbox-proxy one at a time, and restarts the single registry pod.

**Why**
- The sandbox runtime and proxy, the registry front and the mirror worker reach a managed platform only through the charts that its BOM pins.

**Diagrams updated:** none. The connections stay the same. Updated the descriptions of both charts in `c2-containers.md`.
