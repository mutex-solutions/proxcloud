### Added

- **HTTP routing and cookie sessions on load balancers.** A load balancer of a project on Proxmox can send HTTP and HTTPS
  requests to a pool by host and path, redirect them to HTTPS or give a fixed answer. Up to 16 rules on a listener are tried
  in order, and a request that none matches goes to the listener's default pool. A cookie can keep a client on the same
  server, also when the other appliance takes over. Rules and cookies cost nothing extra.
- Operators turn it on for each Proxmox provider under **New resources > HTTP routing and cookie sessions**. It is off by
  default, and load balancers without rules and cookies keep their configuration unchanged. Upgrade every API, job and sync
  process and check the load balancer images first
  ([steps and rollback](https://github.com/mutex-solutions/proxcloud/blob/main/docs/cloud-integration.md#enable-http-routing-for-tenant-load-balancers)).
  When the offer is closed again, rules and cookies in use keep working and can be removed one by one.
- The load balancer page edits the rules, tells a saved configuration from an applied one and keeps your draft when a save is
  refused. In the API, `UPDATE_CONFIG` takes `rules` and `sessionPersistence.type: "cookie"`, and needs the configuration as
  last read in `expected`. A project location with `lbHttpRouting` offers them. `X-Proxcloud-Api-Level` is now `12`.

### Fixed

- A load balancer configuration is no longer saved when its project is suspended or its deletion begins while the change is
  being checked.
- The public port of a TLS or HTTPS listener whose only certificate is still being issued stays closed in the firewall until
  the certificate is there. Before, it was open with nothing listening on it.
