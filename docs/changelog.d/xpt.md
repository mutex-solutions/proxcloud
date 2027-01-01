### Added

- Customers can set, change and remove the reverse name (PTR record) of a public IPv4 address on a server or load balancer, or through the [project API](docs/api.md#reverse-names) at API level 13. The portal checks the name's A record before publishing it.
- Reverse names are off by default. Under **System > Reverse DNS**, operators can enable them per network, copy requests for the address provider or [delegate a reverse zone to PowerDNS](docs/cloud-integration.md#reverse-zones). Setup preserves existing PTR sets and checks every delegated name server.
- Releasing an address starts removal immediately. An address with a managed PTR stays out of the pool until the old name is gone and its TTL has expired, without charges or quota use. For provider-managed names, the next holder sees a warning while the old name still resolves.
