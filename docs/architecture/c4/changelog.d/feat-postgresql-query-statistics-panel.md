## 2026-12-30: on-demand PostgreSQL query statistics

**What changed:** A project-managed database action checks live PostgreSQL readiness and opt-in, uses the existing TLS writer connection and reads up to ten query IDs and aggregate counters for the selected logical database. The native extension function is called with query text disabled. No sampling job, reset or persistent store is added.

**Why:** Customers can identify statements that account for the most execution time without providing a new login or exposing SQL text to the portal.
