### Upgrade notes

- **DNS zones at Cloudflare are off until an operator adds the provider for them.** A site that updates and does nothing keeps its
  zones, records and menus as they are, and nothing is sent to Cloudflare. To roll back to a release before v0.18.0, disconnect the
  zones first: an older API does not know what they are.

### Added

- **A customer can manage a domain that stays at Cloudflare** ([how it works](docs/cloud-integration.md#domains-at-cloudflare)). He
  stores a DNS token and connects the domain; no name server changes, and the site needs no DNS server of its own. Records are read and
  edited like those of any zone: saving a name and type replaces all that stands there. What the portal writes itself it adds and deletes
  value by value, so what other people and programs have at the name is left alone, and a value that somebody put there again himself is
  his. The token proves the domain with a test record, without an ownership challenge.
- **Disconnecting leaves the domain in place.** Only what the portal wrote for the project is taken out, also when the project is
  deleted. When the token was withdrawn or does not see the domain any more, the zone says so and stays in the list.
- New provider kind `dns-hosted`, so far with the Admin API only, and connecting with the API or the MCP tool `create_dns_zone`: forms in
  both consoles follow. The DNS page of the customer console lists connected zones, says where each zone is served and disconnects them.
- **The site's own zone can lie inside a larger domain at Cloudflare** (`config.siteZone` of that provider), such as `apps.example.net` in
  `example.net`. No project writes there, also one that connects the same domain. No server gets a name from it yet; customers can prove a domain for a
  certificate with one CNAME record that leads there.

### Changed

- With `config.siteZone` set, a zone on PowerDNS at or below that ending can be read by its project and not changed any more.
- A name typed into the record editor cannot have a backslash. DNS servers read `\097` as the letter `a`.
- A DNS token that opens a zone cannot be deleted. Disconnect the zone, or enter a new token in its place.
