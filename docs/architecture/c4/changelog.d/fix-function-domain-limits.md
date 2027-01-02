## 2026-12-31: Rate limit and expiry of public function domains

**What changed:**

- **Edge.** The two public proxy replicas no longer divide a function's rate limit. One machine answers for the address at a time and `externalTrafficPolicy: Local` keeps the traffic on its replica, so that replica allows the whole limit.
- **Reconciliation.** A binding without a claim expires seven days after its creation or after the last check that found its CNAME right, and only when that pass got the answer that its CNAME is wrong or missing. No answer removes nothing. Before, it expired seven days after its creation whatever its DNS said. The record keeps the time of the last right answer for drafts too, the API answers the end as `removalAt`, and each removal by the pass commits together with its audit event.

**Why:** The second replica is a standby and never took its half of the limit. A name whose owner did everything right must not be lost because the location is full, and nobody was told that a domain ends.

**Diagrams updated:** none.
