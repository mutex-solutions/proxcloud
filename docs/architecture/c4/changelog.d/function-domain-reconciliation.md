## 2026-12-31: Function domain reconciliation

A minute maintenance job uses a per-provider lease to refresh direct CNAME proof and publish a bounded TLS snapshot to the installed public edge. A resource-version conflict starts a fresh read and build. The certificate service owns issuance, renewal and DNS-01 cleanup; only the public edge can use these certificates. Retiring names remain reserved until the maximum snapshot lifetime, clock skew and stream-check interval have elapsed, without requiring the cluster to be reachable.
