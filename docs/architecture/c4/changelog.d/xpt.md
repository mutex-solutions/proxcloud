## 2026-12-31: Reverse names of public addresses

The project API (level 13) and both consoles use `internal/cloud/reversedns`. Operators enable networks in `dns_reverse_network` and either send grouped provider requests or prepare a `dns_reverse_zone` in PowerDNS. Zone setup checks authoritative PTR sets, parent delegation, RFC 2317 aliases and DS records. Provider changes and setup share the `dns-reverse-zones` lock.

The `reverseNames` maintenance job reconciles `dns_ptr` with allocations and public DNS. Managed writes use the DNS editor's zone lock, an address lock and revision checks. Release retires the holder's request in the allocation transaction. A managed address stays in `pvePublicIp` as an unbilled `dns-hold` until removal is confirmed and the old TTL has expired. Manual removals remain provider requests without reserving the address.

Updated: `c2-containers.md`, `c3-components.md` and `c4-code.md`.
