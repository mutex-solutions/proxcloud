### Fixed

- **Sandbox chart 0.3.2 has a runtime image without the known busybox vulnerabilities** (CVE-2026-38754 and CVE-2026-124747, high severity).
  Only the image that installs the sandbox runtime on the machines changes. From chart 0.3.0 the move restarts the `node-setup` pods,
  one sandbox machine at a time, and no other pod. The proxy keeps its connections, and running sandboxes and functions stay. The
  upgrade plan says so. The platform BOM still pins 0.3.0.
