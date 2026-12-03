## 2026-12-03: the billing configuration's writes validate `settings.timeUnitLimits` (#630, refs #588, no new element)

**What changed:** no container, component or relation. `admin.billingConfigCreate` and `billingConfigUpdate`
(`internal/platform/admin/billingconfigmut.go`, the operator's `POST` and `PUT /api/v1/admin/billing/configuration`)
run `validateTimeUnitLimits` before they store: `400` unless the keys of `settings.timeUnitLimits` are `minute`,
`hour` or `month` and the values whole numbers with `month` 1, `hour` at most 744 and `minute` at most 44640. Absent,
`null` or 0 keeps the default, in the charge and now also in the price display
(`project.timeUnitSizeInMonth`, which multiplied by a stored 0).

**Why:** since #588 `billingjob.Service.billingContext` reads the setting into the charge, as whole numbers, and caps
each cadence at it. The writes stored it unchecked: `hour: 730.5` made every charge pass and the forecast fail on the
read, and `month: 2` charged a month rule twice.

**Diagrams updated:** none (a check inside the admin component).
