### Upgrade notes

- **Billing configuration: saving refuses a `settings.timeUnitLimits` the charge cannot use** (#630, refs #588).
  Saving the configuration now refuses (`400`) a value the charge cannot use: another key than `minute`, `hour` or
  `month`, a fraction, a `month` other than 1, more than 744 hours or 44640 minutes. The upgrade does not rewrite a
  stored value of that kind: correct it in **System → Billing configuration**.

### Fixed

- **Billing: the billing configuration stored any `settings.timeUnitLimits`, which the charge reads since #588**
  (#630, `internal/platform/admin/billingconfigmut.go`). The operator's create and update saved the settings unchecked. The
  charge reads the limits as whole numbers, so `hour: 730.5` made every charge pass and the forecast fail
  (`cannot unmarshal number 730.5 ... of type int`), and the limit is the cap of its cadence, so `month: 2` charged a
  month rule twice. `POST` and `PUT /api/v1/admin/billing/configuration` now answer `400` unless the keys are
  `minute`, `hour` or `month` and the values whole numbers with `month` 1, `hour` at most 744 and `minute` at most
  44640. Absent, `null` or 0 keeps the default, as before. The client's monthly price display now reads 0 (and `null`)
  as the default too, as the charge does: it multiplied by 0 and showed a monthly price of 0.
