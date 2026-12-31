## Runner usage: bounded reconciliation of late evidence

- The slot archive transaction enqueues only an accepted positive replacement of a zero with an original payer. It retains both the original archive time and the independent evidence-recorded time. No history backfill and no new timing source are introduced.
- The native minute pass reads up to 32 eligible corrections per profile, in original archive order. Under the same profile lock as invoice issue, it validates each history record and settles per original UTC month and service. It consumes missing/issued cycles without writing bills, and commits progress together with successful rating. Repeated deliveries or passes cannot add another line for the same slot.
- The worker does not create a previous invoice or seed prices. Standby remains unmetered: continuous eligible placement and pool-state evidence and a matching server rate are still required. Scale-set assignment is not an execution clock.
