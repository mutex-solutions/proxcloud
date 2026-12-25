## 2026-12-25: one writer for customers' DNS zones

**What changed**
- New component "DNS names", `internal/cloud/dnsnames/{engine,rules,lookup}.go`: collection `dns_name`, one row per record and
  owner. `Check`, `Ensure`, `Release`, `AddTXT`, `RemoveTXT`, `PutBack` and `Disconnect` for what the portal writes itself.
- The customer's editor (`SET_RECORD`, `DELETE_RECORD`) and the delete of a zone run under the engine's lock of the zone and
  keep what the portal wrote (`Engine.Edit`).
- `powerdns.Service.Change` writes several changes of a zone in one request, from the sets as they were read.
- New calls from the API to the operator's DNS resolvers, TCP port 53: NS, SOA, DS, A and others, for `POST
  /project/{id}/dns-lookup` and for records that a person adds elsewhere.
- Collections `dns_server`, which gives a PowerDNS server one name for the keys of locks and rows whichever provider shows it, and
  `dns_lookup`, the count of lookups per project and minute over all replicas.
- Maintenance jobs `dnsNames` and `dnsNamesPowerDNS`.

**Why**
- PowerDNS takes whole sets only. Certificates, apps and the customer write at the same names, and without one lock and a record
  of who wrote what each of them takes values of the others along.
- What is about to be written is stored first, so a crash or a lost answer leaves nothing in a zone that nobody knows. No row of
  the portal means that the portal does not touch a record.
- The locks have up to eight connections of their own per replica: the eight that all other advisory locks share can be held for as
  long as a command in a sandbox runs. A waiter holds none.

**Diagrams updated:** c3-components.md (row "DNS names"); c1-context.md (the PowerDNS row)
