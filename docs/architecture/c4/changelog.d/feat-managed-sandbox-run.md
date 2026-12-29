## 2026-12-29: managed sandbox RUN builds

**What changed**
- Managed services checks the shared build infrastructure and publishes RUN readiness separately from digest imports. The console's collection action and ready-row action use the SDK reservation and dispatch path.
- One installation slot covers the durable worker reservation. The gVisor builder receives no registry credentials. The parent pull and single-tag push use separate expiring logins bound to the worker. The existing registry meter accounts for retained images.

**Why**
- A project can build its first template without a bucket or a prior import, without giving customer commands access to the platform or its credentials.

**Diagram updated:** `sandbox-api-port.md` (managed RUN builds).
