### Added

- Tenant load balancer rows report `converged` separately from `ACTIVE`, so clients can wait for both appliances
  to take a configuration. Single-appliance updates now apply source range changes even when HAProxy's configuration
  is unchanged.
