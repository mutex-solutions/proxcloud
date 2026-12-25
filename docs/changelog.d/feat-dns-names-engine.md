### Upgrade notes

- **DNS zones and their records stay as they are.** The upgrade writes nothing to a DNS server. The portal writes a record by itself
  only for something that needs one, so far a certificate that it gets. Without one the two new maintenance jobs have nothing to do.

### Added

- **The portal can look after DNS records beside the customer's own.** The certificates that the portal gets
  are proved this way ([how it works](docs/cloud-integration.md#who-writes-a-zone)). It remembers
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
