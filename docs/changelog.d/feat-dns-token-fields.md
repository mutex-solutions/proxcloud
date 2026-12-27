### Upgrade notes

- Cloudflare tokens need no migration. An upgrade leaves their stored bytes unchanged. Wait for all API replicas to
  finish upgrading before adding a credential for a new provider. Older versions cannot read those credentials, renew
  their certificates or remove pending TXT records. Before rolling back, switch to a CNAME or another proof, finish
  cleanup and remove those credentials. Cloudflare is still the only provider offered.

### Added

- DNS credentials accept `fields` on create and replace. Cloudflare still accepts `token`. `certificate-options` lists
  the field rules and provider capabilities. The read-only MCP tools `list_dns_providers` and `list_dns_credentials`
  show which credentials can connect a zone without exposing keys (`docs/api.md`, `docs/dns-providers.md`).
