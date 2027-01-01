## 2026-12-31: Bound project requests to shared services

- The API coalesces registry catalog refreshes per registry and caches names grouped by project for repository listings only. Decisions that change registry state still use live catalog reads.
- Sandbox alias requests are bounded before the template lock; registry token issuance counts live tokens per customer owner inside the existing project transaction.
- Native Vault checks for a recorded session or workload login, then applies the shared rate limit. Native calls can use at most four lock connections per binding per replica. Additional native requests queue outside the pool, sharing a five-second deadline with lock acquisition. Current rights, binding, and provider checks still run under the lock.
- PowerDNS and Cloudflare validate customer DNS growth through the shared record-set builder. Portal-managed DNS changes and customer deletion remain on their existing paths.
