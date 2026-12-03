## 2026-12-03: each time unit of a bill item is capped on its own rules (Closes #596, no new element)

**What changed:** no container, component or relation. In `internal/platform/pricing/bill_build.go`,
`updateBillItems` and `ProjectedAccrual` measure a pass's cap against this time unit's share of the item
(`ownApplied`, `capAt`): once another time unit has charged the item, the applied amounts of the rules tagged
with this time unit, capped at the pass's cap; the rest of the net stays the other time units' share. The item's
net is that rest plus this time unit's capped amount. Each applied rule records the time unit of the pass that
charged it (`BillItemAppliedPricePlanRule.TimeUnit`, set at creation and by `tagTimeUnit` before the gate), so a
rule replaced mid-month still counts as its time unit's. An untagged entry whose rule no longer rates the item
(written by an older build before a replacement) keeps the item on the old cap for the month. `billing.ProjectMonthEnd` no longer passes a running net:
`ProjectedAccrual` lost its `net` parameter.

**Why:** the cap is one time unit's (limit × this pass's rules), and it was compared with the net of every time
unit on the item, then the whole net was clamped to it. A type priced by an hour rule of 0.064 and a month rule
of 10 stopped its hours at 564 and billed 46.08 instead of 56.08; with a month rule of 100 the hours never
charged. The forecast had the same gate. Counting only the rules of the pass's results would charge a month rule
replaced mid-month a second time; the tag keeps it. An item only one time unit has charged keeps the old cap, so
the seed's plans (one time unit per type) bill as before.

**Diagrams updated:** `c4-code.md`, the billing row of `SaveChargingToBill` (`ownApplied`, new line numbers).
