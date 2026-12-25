### Upgrade notes

- **DNS zones and their records stay as they are.** The upgrade writes nothing to a PowerDNS server. Zones made before keep
  their SOA record, also a wrong one (below); how to repair it is in the
  [docs](docs/cloud-integration.md#powerdns-zones).
- **A project can have at most 50 DNS zones.** One that has more keeps them all and can edit and delete them, but gets no new one
  until it is below 50.

### Added

- **Test connection for a PowerDNS provider**, on its Connection tab (`POST /api/v1/admin/service/{id}/test-dns`). It checks the
  API and its key, the default SOA, and asks every name server for one customer zone, the one with the highest serial: does it
  serve that zone, and with the serial of the server. Without a customer zone it says so and asks none.
- `GET /api/v1/project/{id}/cloud/{resourceId}/records` lists the records of a DNS zone.

### Changed

- **The permission to read a project's cloud resources is enough to read the records of its DNS zones**, in the console and with
  the MCP tool `list_dns_records`, whose answer has the same form as before. Until now that needed the permission to change
  them. The action `LIST_RECORDS` still does.
- The sync reads the zones of a PowerDNS provider once in a run, not once for each project, and a slow DNS server no longer uses
  up the time of the projects.

### Fixed

- **A new DNS zone names your name server in its SOA record** (`internal/cloud/powerdns/powerdns.go`). On a PowerDNS server whose
  `default-soa-content` was never set, it named `a.misconfigured.dns.server.invalid`, which registries can refuse. A value you
  set yourself is still used.
- **A DNS server that answers without data no longer removes zones from the list.** An empty answer counted as "no zones", and
  the sync took the project's zones out of the portal until a later run. The server kept them.
