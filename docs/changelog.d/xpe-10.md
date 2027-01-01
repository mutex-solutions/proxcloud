### Added

- Customers can connect private networks at enabled locations without an extra charge. The networking guide explains
  consent, which ports open with unchanged security groups, and what works across a connection. The operator guide
  covers site eligibility, firewall checks, and how to set up, check and remove a WireGuard tunnel between locations.

### Upgrade notes

- Enable network connections only after both API replicas are upgraded. Before rolling back after using the feature,
  [drain every location](https://github.com/mutex-solutions/proxcloud/blob/main/docs/cloud-integration.md#going-back-to-an-older-version),
  wait for **Drained** everywhere, then stop both replicas before starting the older version. Without the drain, rules
  left behind by a suspended project can admit traffic to a subnet assigned to a new project.
