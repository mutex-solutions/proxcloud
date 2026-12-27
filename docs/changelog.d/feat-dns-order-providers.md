### Changed

- Certificate orders and renewals count a DNS proof as visible only when at least one resolver answers
  and every answer shows the value. Cloudflare-only orders keep the same zone and token choices and
  the 90-second wait from the last write. When another provider covers a name, only one provider may
  match the public delegation. A tie, a mismatch or an unknown delegation gives a DNS or CNAME task
  instead of a write. Cloudflare is still the only provider offered. No migration is needed
  (`internal/cloud/dnsnames/proof.go`, `internal/acme/order.go`).
