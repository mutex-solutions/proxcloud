### Fixed

- **Sandbox chart 0.3.2 has a runtime image without the known busybox vulnerabilities** (CVE-2026-38754 and CVE-2026-124747, high severity).
  The chart also moves the agent-sandbox controller to v1.0.13, which restarts the controller. The platform moves on to chart 0.3.3,
  which carries both. That move also replaces the `node-setup` pods, one sandbox machine at a time, and the proxy's replicas, one at a
  time: a connection still open about two minutes later is cut once. Running sandboxes and functions stay.
