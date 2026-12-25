## 2026-12-25: the API asks the name servers of a PowerDNS provider

**What changed**
- New call from the API to the provider's name servers, TCP port 53: *Test connection* of a PowerDNS provider
  (`internal/cloud/powerdns/connection.go`, `POST /api/v1/admin/service/{id}/test-dns`) asks each of them for the SOA of one
  customer zone and compares the serial with the server's. Only an operator starts it, and only the names stored on the provider
  are asked.
- Component "Sync job": one list of a PowerDNS server's zones serves all projects of a run (`syncjob/inventory.go`, `zonesOf`).
- A zone create reads the server's setting `default-soa-content` before the ownership proof is spent, and sends an SOA with
  the zone when the setting is PowerDNS's placeholder.
- A zone create marks its ownership proof as unconfirmed (`dns_ownership`, `unconfirmedAt`) until the outcome is known, so that a
  zone whose answer was lost counts against the project's 50.
- `GET /project/{id}/cloud/{resourceId}/records` reads a zone's records with the read permission of cloud resources.

**Why**
- PowerDNS had no connection test, a zone got the SOA of a server that does not exist, and every project's sync loaded all zones
  of the server.

**Diagrams updated:** c1-context.md (the PowerDNS arrow and row); the text on DNS ownership in c3-components.md.
