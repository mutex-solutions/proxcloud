## 2026-12-25: DNS zones that stay at Cloudflare

**What changed**
- New provider kind `dns-hosted` (`externalservice.IsHostedDNS`). A project connects a domain with its own DNS token: a `DNS_ZONE` row
  with `data.zone.backend` `cloudflare` and the external id `<zone id>/<project id>`
  (`internal/platform/project/cloud_zones_hosted.go`). Optional `config.siteZone` and `config.credentialId`: the site's own zone, opened
  as the project id `site`.
- `dnsnames.CloudflareZone` is the second backend of the names engine beside PowerDNS, for its own records and the customer's editor.
- `Place.Reserved`: names at the site's zone are refused to every project, in `Ensure`, `AddTXT`, `PutBack` and `Edit`.
- `Engine.Disconnect` takes the portal's values out one by one and lets the row go under the lock of the zone. The project's teardown
  does the same, before its DNS tokens go.
- The services sync refreshes the state of connected zones (`WithHostedZones`). It is no reconcile.

**Why**
- Most customers have their domain at a DNS host already. Moving it to write one record is a large step with its own risks, and a
  site without a DNS server can offer names and certificates this way.
- The zone rows belong to a provider, like every resource, so an operator switches the feature on, and attaching, regions and the menu
  work as for PowerDNS. No provider, no change.
- The id of the project is in the external id because two projects of one firm may connect one domain. The zone id is the key of the
  lock and of the names, so a name still has one owner.
- Cloudflare's API deletes by id and does a batch whole or not at all. A library that looks records up by name and type would take the
  customer's own SRV values along.
- Work under the lock of a zone looks the project's zones up again there. What found the zone before a disconnect, or before the site took a
  name in it, does nothing by the old answer. For the second, all such work shares the lock `dns-site-names`, and the save of a site zone
  takes it alone.
- A row of `dns_name` keeps the ids of the records at Cloudflare. By its text alone a value that somebody deleted and added again would
  count as the portal's, and go with the next release.

**Diagrams updated:** c1-context.md (the Cloudflare row); c3-components.md (rows "DNS tokens" and "DNS names")
