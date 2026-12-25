### Upgrade notes

- **DNS zones and their records stay as they are.** The upgrade writes nothing to a DNS server, and the portal adds, changes or
  removes no record by itself: nothing asks it to yet. The two new maintenance jobs then have nothing to do.

### Added

- **The portal can look after DNS records beside the customer's own.** This is the base for certificates and apps that write
  their records themselves; nothing uses it yet ([how it works](docs/cloud-integration.md#who-writes-a-zone)). It remembers
  each value it wrote and touches nothing else. A record that serves something stays until somebody agreed to replace exactly what
  he saw, mail moves last, and what was replaced can be put back. A record that somebody changed by hand since stays as he left it.
  Where the portal cannot write, it says which record to add and looks for it.
- `GET /api/v1/project/{id}/dns-names`, `POST .../dns-names/{nameId}/put-back`, and `POST /api/v1/project/{id}/dns-lookup`, which
  says who serves a domain in public.

### Changed

- **Two changes of the same DNS zone no longer run at the same time.** The second waits, and answers `409` after 10 seconds. A script
  that writes hundreds of records of one zone at once has to send them one after another, or try again on `409`.
- An API replica opens up to eight more database connections, when it needs them for the locks of DNS zones.
- **A record that is switched off on the DNS server stays off when a customer saves the list it is in.** Until now saving
  switched it on. To switch it on, delete the record and add it again, or do it on the server.
