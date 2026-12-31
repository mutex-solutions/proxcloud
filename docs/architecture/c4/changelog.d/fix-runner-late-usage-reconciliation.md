## 2026-12-31: Bounded reconciliation of late runner usage

- The slot archive transaction enqueues only an accepted positive replacement of a zero with an original payer. It retains both the original archive time and the independent evidence-recorded time. No history backfill is introduced.
- The native minute pass reads up to 32 eligible corrections per profile, in original archive order. Under the same profile lock as invoice issue, it validates each history record and settles per original UTC month and service. Missing or issued cycles do not change a bill; missing or inapplicable prices and unavailable providers defer the receipt and let other work take its place. Only the previous month is also scanned for older worker receipts. Repeated deliveries or passes cannot add another line for the same slot.
- The worker does not create a previous invoice or seed prices.
