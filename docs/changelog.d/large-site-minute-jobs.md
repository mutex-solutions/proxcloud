### Fixed

- **Network changes no longer fail while many peerings are connected.** The minute check of connected peerings held the
  site's network lock almost without a pause, so other network changes could end with `409` after 20 seconds. It now takes
  the lock only for a peering that must change. Measured with 300 peerings and 10 ms for each answer of Proxmox: the check
  takes 7 instead of 29 seconds, and another change waits milliseconds for the lock.
- **Charges stay on time with a large archive.** Each charge read all archived resources. They now have indexes, which the
  portal builds in the background after the upgrade, as it does for the audit log.
- **Faster on large sites:** the minute reading of servers looks up the network speeds once instead of once for each
  project. The project's public addresses, and the operator's reverse zones, reverse name requests and job page, need far
  fewer database reads.
