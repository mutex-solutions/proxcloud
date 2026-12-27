### Added

- Projects can use [DigitalOcean tokens](docs/dns-providers.md#digitalocean) for certificates only.
  The `domain:read` and `domain:update` scopes allow DNS changes on every domain in the team.
  Use the CNAME instead if offered. Tested against a fake API only.
