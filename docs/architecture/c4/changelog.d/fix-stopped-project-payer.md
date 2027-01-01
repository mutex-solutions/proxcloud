## 2026-12-31: a move of a project keeps its time

- `settleMove` writes `project.billingPayerSince`, charges a stopped project on the profile it leaves up to `billingStoppedAt`,
  and ends the charge of cut-off rentals first. The minute and hour passes (`projectResources`) charge a resource from before that
  time, or from before the profile's `activatedAt`, from the end of its unit (`chargeFrom`), and nothing on a pass that closes
  before it.
- Two database triggers, installed by `billingjob.Service.Prepare`, keep who paid, also for writes of an older replica:
  `project_stop_payer` (`project.EnsureStopPayer`) sets `project.billingStoppedPayer` with each stop, and `usage_metrics_payer`
  (`metrics.Repo.EnsurePayers`) sets `usageMetrics.payerId` and `payers` with each write of the traffic totals. The second holds
  the project's row, which a move writes before it charges the profile left: a sample is in that charge or the profile joined's.
  `ServerProvider` rates the part of the payer it resolves for (`BillingContext.PayerID`).
- `ChargeStoppedProject` reads the project again under `project.WithPayerKept`. No path charges a stop from before the payer's time
  or of another payer (`paidBy`). A charge into a month that is over opens no bill and needs the payer at the stop to be known. In
  the first hour of a month `chargeProjectAt` closes the month before first.
