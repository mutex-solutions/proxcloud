## 2026-12-31: Sandbox chart 0.3.3 with newer runtime and proxy images

**What changed:** The chart `proxcloud-sandbox` 0.3.3 pins the runtime and proxy builds of `72e78fcc`, whose sources are those of `main` `09eaad6e`. The upgrade plan names what a move to it restarts: the `node-setup` pods, one machine at a time, and the replicas of sandbox-proxy, one at a time. From below 0.3.2 the agent-sandbox controller restarts too.

**Why:** The fixes made in both programs since the last builds reach a managed platform only through the images that the chart names.

**Diagrams updated:** none. See the chart's row in `c2-containers.md`.
