### Upgrade notes

- **Billing: a resource type priced on two time units is billed for both** (#596). Only a site whose operator wrote
  rules of two time units for one type (an `hour` and a `month` rule, say) is concerned; the seed has none. Such a
  type was under-billed, and from this release each time unit is billed in full. On the month's `OPEN` bill the
  first passes after the upgrade catch up: the hours or minutes the old cap held back are charged from where they
  stopped, and a `month` rule that never charged is charged once. A line the old cap had clamped can end the month
  short by up to one pass's amount. A `month` rule replaced mid-month is not charged twice, on a type of one time
  unit or of two. An item whose rule was replaced before the upgrade, in the month of the upgrade, keeps the old
  cap until that month ends, so it bills what the previous release did. Bills of past months do not change. Each applied rule of a bill item now records the time unit
  that charged it (`timeUnit`); a portal rolled back ignores it. List the types concerned with
  `SELECT doc->>'resourceType', array_agg(DISTINCT doc->>'timeUnit'), array_agg(DISTINCT doc->>'pricePlanId')
  FROM "pricePlanRule" GROUP BY 1 HAVING count(DISTINCT doc->>'timeUnit') > 1;`.

### Fixed

- **A resource type priced on two time units is capped per time unit** (Closes #596,
  `internal/platform/pricing/bill_build.go`, `internal/platform/pricing/bill.go`,
  `internal/platform/billing/forecast.go`). A charge pass rates the rules of its own time unit, and its cap is one
  month of those rules (limit × this pass's rules). The gate compared that cap with the item's net across every time
  unit, and the net was then clamped to it. With an hour rule of 0.064 and a month rule of 10 on one type, the hours
  stopped at 564 and a 30-day month billed 46.08 instead of 56.08; with a month rule of 100 the hour rule never
  charged. Each applied rule of a bill item now records the time unit of the pass that charged it (`timeUnit`), and
  each pass tags the applied rules of its results before the gate, so an entry an older build wrote is tagged while
  its rule still rates the resource. Once another time unit has charged an item, a pass measures its cap against its
  own share: the applied amounts of the rules tagged with its time unit (an untagged entry counts when its rule is in
  the pass's results; one whose rule is not keeps the item on the old cap for the month), capped at its cap. The rest of the net is the other time units' share as their passes capped
  it, and the item's net is that rest plus this pass's capped amount. A rule that no longer rates the resource (a
  plan change, a resize onto a rule with another filter) keeps its tag, so a month rule replaced mid-month is not
  charged twice: next to an hour rule, 10 replaced by 10 bills 56.08 and 10 replaced by 20 bills 66.08 (one month
  at the highest rule), as on a type of one time unit. An item only one time unit has charged keeps the old cap, so a type
  priced on one time unit (every type of the seed) bills as before. The month-end forecast (`ProjectedAccrual`) has
  the same gate and is fixed with it. A new test charges an hour rule and a month rule over a whole 30-day month and
  expects 56.08 (and 146.08 with a month rule of 100), in both pass orders; on the previous `main` it gets 46.08 and
  100. Another replaces the month rule at hour 360, with and without tags written by an older build, and expects
  56.08 and 66.08. `TestBillingEquality` prices every type on all three time units, so its golden moves for the
  items charged by more than one: the pre-cycle volume bills its minute, hour and month rules (5195.88, was 3218.4),
  the traffic line's minutes are no longer frozen at 119, November's servers keep their first minutes and hour next
  to the month, and `vm-nomark` pays its prorated month once (October 1.5174…, was 1.9378…, which held it twice).
  The 57 states of items charged by one time unit are unchanged. Not verified on a lab.
